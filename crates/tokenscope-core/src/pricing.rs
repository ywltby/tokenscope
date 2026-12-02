//! 模型价格表：USD / 百万 token，四类单价（input / output / cache 写 / cache 读）。
//! 键与查询统一经 `normalize_model_id` 归一化（lowercase、`.` → `-`，保留
//! `vendor/` 渠道信息），再取最后一个 `/` 之后的行为匹配键（`match_key`）。
//! 匹配分阶段（Task 2A）：先完整匹配（含 variant → 无 variant 回退），完整
//! 匹配无结果时再做有边界前缀匹配（`gpt-5` 不得命中 `gpt-50`）；同一末段
//! 键可对应多个渠道/来源候选，估算时按本次请求条件逐一计算总费用，取最高
//! 者作为保守估算（并列按来源优先级 > 完整匹配 > 前缀更长 > 原始键）。
//!
//! Task 1（2026-10-06）三层来源（编译期内置表已移除，未收录模型始终
//! unknown，无任何静态 fallback）：
//! - 外置：`~/.tokenscope/pricing.toml`（用户补充/覆盖，最高优先）；
//! - models.dev：主源（在线同步 / 本地快照离线兜底，含显示名）；
//! - OpenRouter：补充源（在线同步 / 本地快照，含显示名）。
//!
//! 未收录模型返回 None，由聚合层按 unknown 单独呈现——不得按 0 静默吞掉（M1 不变量 5）。

use std::path::{Path, PathBuf};

use anyhow::Context;

use crate::decimal::Decimal;
use serde::{Deserialize, Serialize};

use crate::model::{AgentKind, TokenCounts};
use crate::model_display;
use crate::openrouter;

mod model_stats;
mod rollup;

pub use crate::model_display::{
    DisplayNameReason, DisplayNameResolution, SnapshotAvailability, SourceLookupStatus,
};

const TIER_EXTERNAL: u8 = 0;
const TIER_MODELSDEV: u8 = 1;
const TIER_OPENROUTER: u8 = 2;

/// v0.9.4 补修一：**已核实**的跨渠道别名对（结构身份键 → 规范身份键）。
///
/// 真实 models.dev 快照里同一末段可能有数十个渠道候选（本机 `claudefable52`
/// 有 24 个），「末段精确命中唯一可信模型才确认」会因歧义放弃归一。这一对
/// 经人工核实为同一模型，映射**先于**价格目录判断，因此候选增删、排序变化
/// 或完全没有价格快照时仍归一组。
///
/// 按完整结构键**精确**匹配（含 `/` 渠道与 `: 变体` 结构），所以 `:free` /
/// `:thinking` / 显式空变体 / 日期后缀 / 未确认渠道前缀都不命中，仍各自独立。
/// 规范写法映射到自身，故 `canonical` 幂等。新增条目必须先核实两侧确为同一
/// 模型版本——宁可少合并，不可误合并。
const CONFIRMED_MODEL_ALIASES: &[(&str, &str)] = &[("claudefable52", "anthropic/claudefable52")];

/// 归一化模型标识（键与查询共用同一函数，MP01）：按 `ModelIdentity` 解析结构后
/// 做等价化——ASCII 转小写、删除 `-` / `.` / `_`，保留 `/` 渠道结构与 `: 变体`
/// 结构。渠道名等**元数据展示**仍用原文，不走本函数。
pub fn normalize_model_id(s: &str) -> String {
    crate::model_identity::ModelIdentity::parse(s).identity_key()
}

/// 匹配键：末段（最后一个 `/` 之后）的等价键（Task 2A 候选键 + MP01 等价化）。
/// `nano-gpt/qwen/qwen3.8-27b:thinking` → `qwen3827b:thinking`——不同渠道的同名
/// 模型汇入同一候选组，由估算按费用裁决。
fn match_key(raw: &str) -> String {
    crate::model_identity::ModelIdentity::parse(raw)
        .leaf_key()
        .to_string()
}

/// 展示序（稳定）：按 display 再按 name 字典序比较——用于同前缀多条目择一。
fn entry_display_order(a: &Entry, b: &Entry) -> bool {
    let key = |e: &Entry| {
        (
            e.display.clone(),
            e.name.clone().unwrap_or_default(),
            e.tier,
        )
    };
    key(a) < key(b)
}

/// 归一后基名为空（`provider/-._`、`-._`）→ 不是有效价格键：拒绝入库并由调用方
/// 给出诊断（查询端同样拒绝空键，这里从源头保证空键不进入价格表）。
fn empty_model_key(display: &str) -> bool {
    crate::model_identity::ModelIdentity::parse(display).is_empty_key()
}

#[derive(Debug, Clone)]
struct Entry {
    /// 归一化前缀（匹配用）。
    prefix: String,
    /// 原始写法（GUI 展示用）。
    display: String,
    name: Option<String>,
    /// Task 1：基础价 + 可选分段（flat 四价读取时包装成无分段计划）。
    pub plan: PricePlan,
    tier: u8,
}

/// 单价三态（缓存读取定价解析计划 Task 2）：
/// - `Unknown`：未知（缺价 ≠ 免费，token 进 unknown，不按 0 计费）；
/// - `Fixed(v)`：明确数值（显式 0 = 免费，与"未知"严格区分）；
/// - `SameAsInput`：显式声明沿用同一解析层（基础 / 分段 / 时间档）最终
///   生效的输入单价。当前仅允许用于 `cache_read`，其他分项在加载校验时
///   整体拒绝（不静默改语义）。
///
/// serde 线格式：`Fixed` → 数字、`SameAsInput` → `"same_as_input"`、
/// `Unknown` → null。与旧 v4 索引/计划里 `Option<Decimal>` 的线格式完全兼容
/// （数字 / null / 缺省语义不变），因此旧索引可直接按 v5 语义读取。
#[derive(Debug, Clone, Default, PartialEq)]
pub enum RateSpec {
    #[default]
    Unknown,
    Fixed(Decimal),
    SameAsInput,
}

impl serde::Serialize for RateSpec {
    fn serialize<S: serde::Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        match self {
            RateSpec::Unknown => serializer.serialize_none(),
            RateSpec::Fixed(v) => v.serialize(serializer),
            RateSpec::SameAsInput => serializer.serialize_str("same_as_input"),
        }
    }
}

impl<'de> serde::Deserialize<'de> for RateSpec {
    fn deserialize<D: serde::Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        let raw = Box::<serde_json::value::RawValue>::deserialize(deserializer)?;
        let text = raw.get();
        if text == "null" {
            return Ok(Self::Unknown);
        }
        if text.starts_with('"') {
            let value: String = serde_json::from_str(text).map_err(serde::de::Error::custom)?;
            if value == "same_as_input" {
                return Ok(Self::SameAsInput);
            }
            return Decimal::parse_stored(&value)
                .map(Self::Fixed)
                .map_err(serde::de::Error::custom);
        }
        Decimal::parse_stored_json_number(text)
            .map(Self::Fixed)
            .map_err(serde::de::Error::custom)
    }
}

impl RateSpec {
    /// `Option<Decimal>` → 三态（None = Unknown；显式 0 保留为 Fixed(0)）。
    /// models.dev / OpenRouter 等数值来源的保守转换入口。
    pub fn fixed_or_unknown(v: Option<Decimal>) -> Self {
        match v {
            Some(x) => RateSpec::Fixed(x),
            None => RateSpec::Unknown,
        }
    }

    /// 直接解析为数值单价：仅 `Fixed`；`SameAsInput` 必须由调用方按解析
    /// 顺序（先解析 input）引用输入价，`Unknown` 保持未知——任何路径都
    /// 不允许把 Unknown 变成 0。
    pub fn resolve_direct(&self) -> Option<Decimal> {
        match self {
            RateSpec::Fixed(v) => Some(v.clone()),
            _ => None,
        }
    }

    /// 显式值优先：Unknown 回退到下一层（分段 > 时间规则 > 基础价）。
    /// `SameAsInput` 算显式声明，不触发回退。
    pub fn or_explicit(self, fallback: RateSpec) -> RateSpec {
        if self == RateSpec::Unknown {
            fallback
        } else {
            self
        }
    }
}

/// 断言便利桥：`Fixed(v) == Some(v)`、`Unknown == None`、
/// `SameAsInput` 与任何 `Option<Decimal>` 都不等（三态互不混淆）。
/// 主要供测试断言沿用 `Some(x)` 字面量书写。
impl PartialEq<Option<Decimal>> for RateSpec {
    fn eq(&self, other: &Option<Decimal>) -> bool {
        match (self, other) {
            (RateSpec::Fixed(v), Some(o)) => v == o,
            (RateSpec::Unknown, None) => true,
            _ => false,
        }
    }
}

impl PartialEq<RateSpec> for Option<Decimal> {
    fn eq(&self, other: &RateSpec) -> bool {
        other == self
    }
}

/// N18：缓存写分档单价（5 分钟 / 1 小时）。仅当来源**有依据**地提供
/// 分档价时才存在：外置 pricing.toml 显式 `cache_write_5m/1h` 键、
/// models.dev 快照显式字段，以及 Anthropic 官方渠道候选的派生规则
/// （见 models.dev 转换处注释——Claude Code 可能路由到任意提供商，
/// 绝不按应用名套倍率）。`Unknown` 档 = 该档缺价 → 可信分档事件的
/// 写费不完整（不得用写入总单价冒充分档价）。
#[derive(Debug, Clone, PartialEq, serde::Serialize, serde::Deserialize)]
pub struct CacheWriteTiers {
    pub five_min: RateSpec,
    pub one_hour: RateSpec,
}

/// Task 1：四类单价的规范载体。每项三态（RateSpec）：缺省 Unknown——
/// 分段/基础价缺键即未知，不静默为 0；显式 0 = 免费；cache_read 可声明
/// same_as_input（同层输入价）。
///
/// N18：`cache_write_tiers` 是本层的**可选**缓存写分档价，层级语义与四类
/// 单价完全一致（分段显式值 > 时间规则显式值 > 基础层显式值）——来源
/// **有依据**地在同一层声明分档时才参与；None = 该层未声明分档，由下一
/// 层回退决定，全部层都缺 = 分档价未知（估算按不完整处理）。
#[derive(Debug, Clone, Default, PartialEq, serde::Serialize, serde::Deserialize)]
#[serde(default)]
pub struct PriceRates {
    pub input: RateSpec,
    pub output: RateSpec,
    pub cache_write: RateSpec,
    pub cache_read: RateSpec,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub cache_write_tiers: Option<CacheWriteTiers>,
}

impl PriceRates {
    /// 四个数值来源（models.dev / OpenRouter / 旧索引扁平字段）的保守转换：
    /// None = Unknown，显式值 = Fixed。分档价不在数值来源里，恒 None
    /// （分档只能来自显式声明或可证明的派生，见调用方）。
    pub fn from_options(
        input: Option<Decimal>,
        output: Option<Decimal>,
        cache_write: Option<Decimal>,
        cache_read: Option<Decimal>,
    ) -> Self {
        Self {
            input: RateSpec::fixed_or_unknown(input),
            output: RateSpec::fixed_or_unknown(output),
            cache_write: RateSpec::fixed_or_unknown(cache_write),
            cache_read: RateSpec::fixed_or_unknown(cache_read),
            cache_write_tiers: None,
        }
    }
}

/// 计价依据（Task 1）：当前来源统一 PromptTokens；其余为将来复用保留。
#[derive(Debug, Clone, Copy, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
pub enum PricingBasis {
    #[serde(rename = "prompt_tokens")]
    PromptTokens,
    #[serde(rename = "input_tokens")]
    InputTokens,
    #[serde(rename = "output_tokens")]
    OutputTokens,
    #[serde(rename = "total_tokens")]
    TotalTokens,
}

/// 档位应用方式（Task 1）：整笔请求切换档位；marginal 为将来扩展点。
#[derive(Debug, Clone, Copy, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
pub enum PricingApplication {
    #[serde(rename = "whole_request")]
    WholeRequest,
}

/// 有界分段：`[min_tokens, max_tokens)`，max None = 无上限。
/// prices 各项 None = 沿用基础价（显式 Some(0.0) 才是真免费）。
#[derive(Debug, Clone, serde::Serialize, serde::Deserialize)]
pub struct PriceSegment {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub label: Option<String>,
    pub min_tokens: u64,
    #[serde(default)]
    pub max_tokens: Option<u64>,
    pub prices: PriceRates,
}

/// 通用价格计划：基础价 + 零个或多个有界分段 + 零个或多个峰谷时间规则。
#[derive(Debug, Clone, Default, serde::Serialize, serde::Deserialize)]
pub struct PricePlan {
    #[serde(default)]
    pub basis: Option<PricingBasis>,
    #[serde(default)]
    pub application: Option<PricingApplication>,
    pub base: PriceRates,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub segments: Vec<PriceSegment>,
    /// Task 4A：峰谷时间规则。请求时间命中规则时，其价格作为分段之后的
    /// 回退层（segment ?? schedule/period ?? base）；多条规则同时命中时
    /// 各自计价取最高，不从不同规则逐项拼价。
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub schedules: Vec<PriceSchedule>,
}

/// 峰谷时间规则（Task 4A）：规则时区下的左闭右开时间窗 + 价格覆盖。
#[derive(Debug, Clone, Default, serde::Serialize, serde::Deserialize)]
pub struct PriceSchedule {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub label: Option<String>,
    /// IANA 时区名（如 "Asia/Shanghai"）；None = UTC。
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub timezone: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub periods: Vec<SchedulePeriod>,
    /// 规则级价格（无 period 命中时作为该规则的基础覆盖）。
    pub prices: PriceRates,
    /// 规则内可选上下文分段（缺省时沿用 plan.segments）。
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub segments: Vec<PriceSegment>,
}

/// 一段时间窗 + 价格覆盖：`[start_time, end_time)` 本地规则时区，
/// "HH:MM"；weekdays None = 每天星期限制。
#[derive(Debug, Clone, Default, serde::Serialize, serde::Deserialize)]
pub struct SchedulePeriod {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub label: Option<String>,
    pub start_time: String,
    pub end_time: String,
    /// 星期限制（规范化小写三字母 mon/tue/wed/thu/fri/sat/sun）。
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub weekdays: Option<Vec<String>>,
    pub prices: PriceRates,
}

fn rates_bytes(rates: &PriceRates) -> Result<usize, String> {
    use crate::report::retained::ByteCount;
    let mut n = ByteCount::default();
    let base = [
        &rates.input,
        &rates.output,
        &rates.cache_write,
        &rates.cache_read,
    ];
    let tiers = rates
        .cache_write_tiers
        .iter()
        .flat_map(|t| [&t.five_min, &t.one_hour]);
    for rate in base.into_iter().chain(tiers) {
        if let RateSpec::Fixed(value) = rate {
            n.add(value.heap_bytes())?;
        }
    }
    Ok(n.get())
}

/// RC05：价格计划被保留时的堆占用（分段 + 峰谷规则，含规则内嵌套分段）。
fn plan_bytes(p: &PricePlan) -> Result<usize, String> {
    use crate::report::retained::{ByteCount, vec_bytes};
    let mut n = ByteCount::default();
    n.add(rates_bytes(&p.base)?)?;
    n.add(vec_bytes(&p.segments)?)?;
    for s in &p.segments {
        n.add(segment_bytes(s)?)?;
    }
    n.add(vec_bytes(&p.schedules)?)?;
    for s in &p.schedules {
        n.add(schedule_bytes(s)?)?;
    }
    Ok(n.get())
}

/// RC05：单个上下文分段的堆占用（仅 `label` 有堆分配）。
fn segment_bytes(s: &PriceSegment) -> Result<usize, String> {
    use crate::report::retained::{ByteCount, opt_string_bytes};
    let mut n = ByteCount::default();
    n.add(opt_string_bytes(&s.label)?)?;
    n.add(rates_bytes(&s.prices)?)?;
    Ok(n.get())
}

/// RC05：单条峰谷时间规则的堆占用（label/timezone/periods/weekdays/嵌套分段）。
fn schedule_bytes(s: &PriceSchedule) -> Result<usize, String> {
    use crate::report::retained::{
        ByteCount, opt_string_bytes, string_bytes, strings_bytes, vec_bytes,
    };
    let mut n = ByteCount::default();
    n.add(opt_string_bytes(&s.label)?)?;
    n.add(rates_bytes(&s.prices)?)?;
    n.add(opt_string_bytes(&s.timezone)?)?;
    n.add(vec_bytes(&s.periods)?)?;
    for p in &s.periods {
        n.add(opt_string_bytes(&p.label)?)?;
        n.add(rates_bytes(&p.prices)?)?;
        n.add(string_bytes(&p.start_time)?)?;
        n.add(string_bytes(&p.end_time)?)?;
        if let Some(days) = &p.weekdays {
            n.add(strings_bytes(days)?)?;
        }
    }
    n.add(vec_bytes(&s.segments)?)?;
    for seg in &s.segments {
        n.add(segment_bytes(seg)?)?;
    }
    Ok(n.get())
}

/// 分段区间不变量：有序、不重叠、无空洞、无上限段必须最后。
/// 返回 Err = 不可计价的规则（调用方跳过并给出诊断，不猜测）。
pub(crate) fn validate_segment_rules(segments: &[PriceSegment]) -> Result<(), String> {
    let mut prev_max: Option<u64> = None;
    for (i, s) in segments.iter().enumerate() {
        if s.max_tokens.is_some_and(|m| m <= s.min_tokens) {
            return Err(format!(
                "分段 {i}: max_tokens({:?}) 必须大于 min_tokens({})",
                s.max_tokens, s.min_tokens
            ));
        }
        match prev_max {
            Some(pm) => {
                if s.min_tokens < pm {
                    return Err(format!(
                        "分段 {i}: min_tokens({}) 与上一分段重叠（上一段上限 {pm}）",
                        s.min_tokens
                    ));
                }
                if s.min_tokens > pm {
                    return Err(format!(
                        "分段 {i}: min_tokens({}) 与上一分段上限 {pm} 存在空洞",
                        s.min_tokens
                    ));
                }
            }
            // 上一段无上限：其后不允许再有分段（非单调/覆盖不明）。
            None if i > 0 => {
                return Err(format!("分段 {i}: 上一分段无上限，其后不允许再有分段"));
            }
            None => {}
        }
        prev_max = s.max_tokens;
    }
    Ok(())
}

/// 校验价格计划：非负价格、区间有序不重叠、有上限分段后不得再有分段；
/// `SameAsInput` 只允许出现在 cache_read（其他分项整条拒绝，不猜语义）。
/// 返回 Err = 不可计价的规则（调用方跳过并给出诊断，不猜测）。
pub fn validate_price_plan(plan: &PricePlan) -> Result<(), String> {
    let mut groups: Vec<(String, &PriceRates)> = vec![("base".to_string(), &plan.base)];
    groups.extend(
        plan.segments
            .iter()
            .enumerate()
            .map(|(i, s)| (format!("分段 {i}"), &s.prices)),
    );
    for (name, r) in groups {
        if let Some((comp, v)) = invalid_rate(r) {
            return Err(format!("{name} 分项 {comp} 价格非法（须为有限非负）: {v}"));
        }
        if let Some(comp) = same_as_input_violation(r) {
            return Err(format!(
                "{name} 分项 {comp} 不支持 same_as_input（当前仅 cache_read 可声明沿用输入价）"
            ));
        }
    }
    validate_segment_rules(&plan.segments)
}

/// 合法单价条件（R06 统一口径）：有限且非负。所有来源（外置/在线解析/
/// 本地快照/当前版索引恢复）共用；NaN/inf/-inf 与负价同等非法。
fn valid_rate_value(v: &Decimal) -> bool {
    !v.is_negative() && v.validate_output_bounds().is_ok()
}

/// 价格组内非法数值检查（Fixed 才是数值；Unknown/SameAsInput 无数值语义）。
/// 非法 = 非有限（NaN/±inf）或负。调用方必须拒绝所在候选条目——不得把
/// 非法显式值改成 Unknown（会悄悄恢复基础价并伪装 complete）。
fn invalid_rate(r: &PriceRates) -> Option<(&'static str, &Decimal)> {
    for (comp, spec) in [
        ("input", &r.input),
        ("output", &r.output),
        ("cache_write", &r.cache_write),
        ("cache_read", &r.cache_read),
    ] {
        if let RateSpec::Fixed(v) = spec
            && !valid_rate_value(v)
        {
            return Some((comp, v));
        }
    }
    None
}

/// F05：完整计划的数值校验——索引恢复入口先把扁平字段归一成完整计划，
/// 再用本函数统一校验，不得存在未校验的恢复通道。
/// N18：分档单价的合法性——Fixed 须为有限非负；SameAsInput 对分档
/// 无意义（输入价沿用不适用于"两次写入"），显式拒绝；Unknown = 该档
/// 缺价（合法，估算按不完整处理）。
fn tier_rate_invalid(spec: &RateSpec) -> bool {
    match spec {
        RateSpec::Fixed(v) => !valid_rate_value(v),
        RateSpec::SameAsInput => true,
        RateSpec::Unknown => false,
    }
}

/// N18：models.dev 候选的缓存写分档来源。
///
/// - 显式字段（`cost.cache_write_5m/1h`）一旦存在即直接采用（快照层
///   已透传），缺档 = Unknown；
/// - 否则仅对 **Anthropic 官方渠道**（provider id 恰为 `anthropic`）
///   派生：官方文档价 5 分钟写入 = 1.25 × 基础输入、1 小时写入 =
///   2 × 基础输入（依据 docs/research/2026-10-27-usage-semantics-cross-tool-
///   audit.md §4.5 引用的 Anthropic 定价）。派生以候选自身发布价自证：
///   仅当其 `cache_write` 与 1.25 × 输入一致（精确相等）才认定
///   该候选确为官方 API 价并派生 1 小时档；否则不派生（宁可缺价，
///   估算按不完整处理）。Bedrock/Vertex/OpenRouter 等其他渠道一概
///   不派生——Claude Code 应用日志可能路由到任意提供商，绝不按
///   应用名套倍率。
///
/// 显式字段优先；两者都缺时才考虑派生。
fn explicit_tiers(five_min: Option<Decimal>, one_hour: Option<Decimal>) -> Option<CacheWriteTiers> {
    if five_min.is_some() || one_hour.is_some() {
        return Some(CacheWriteTiers {
            five_min: RateSpec::fixed_or_unknown(five_min),
            one_hour: RateSpec::fixed_or_unknown(one_hour),
        });
    }
    None
}

/// N18：Anthropic 官方分档派生（自证）——5 分钟写 = 1.25 × 输入、
/// 1 小时写 = 2 × 输入（依据 §4.5 引用的官方文档价）。仅当该层发布价
/// 自身满足 `cache_write == 1.25 × input`（精确相等）才认定派生
/// 依据充分；否则不派生（宁可缺价 → 估算按不完整处理）。绝不按应用名
/// 或渠道名套倍率。
fn anthropic_derived_tiers(
    input: Option<Decimal>,
    write: Option<Decimal>,
) -> Option<CacheWriteTiers> {
    let input = input.filter(|p| !p.is_zero() && !p.is_negative())?;
    let write = write?;
    let multiplier = Decimal::parse_input("1.25").expect("constant valid rate");
    if write != input.checked_mul(&multiplier)? {
        return None;
    }
    let one_hour = input.checked_mul(&Decimal::from(2u64))?;
    if !valid_rate_value(&one_hour) {
        return None;
    }
    Some(CacheWriteTiers {
        five_min: RateSpec::Fixed(write),
        one_hour: RateSpec::Fixed(one_hour),
    })
}

/// N18：条目基础层分档价——显式字段优先，否则仅 Anthropic 官方渠道
/// （provider 恰为 `anthropic`）按该条目自身发布价自证派生。
fn modelsdev_cache_write_tiers(e: &crate::modelsdev::SnapshotEntry) -> Option<CacheWriteTiers> {
    if let Some(tiers) = explicit_tiers(e.cache_write_5m.clone(), e.cache_write_1h.clone()) {
        return Some(tiers);
    }
    if e.id.split_once('/').map(|(p, _)| p) != Some("anthropic") {
        return None;
    }
    anthropic_derived_tiers(e.input.clone(), e.cache_write.clone())
}

/// N18：**分段**分档价——显式字段优先；否则仅 Anthropic 官方渠道按该
/// 分段自身数据自证派生（高档 input=6、cache_write=7.5 = 1.25 × 6 →
/// 1h = 12）。其他渠道/自证不通过 → None（分档价未知）。
fn modelsdev_segment_cache_write_tiers(
    provider: &str,
    s: &crate::modelsdev::SnapshotSegment,
) -> Option<CacheWriteTiers> {
    if let Some(tiers) = explicit_tiers(s.cache_write_5m.clone(), s.cache_write_1h.clone()) {
        return Some(tiers);
    }
    if provider != "anthropic" {
        return None;
    }
    anthropic_derived_tiers(s.input.clone(), s.cache_write.clone())
}

/// T1（2026-11-13）：OpenRouter 条目基础层分档价——与 models.dev 的
/// Anthropic 官方渠道同规则：仅官方渠道（条目 id 渠道前缀恰为
/// `anthropic`，`anthropic/…:batch` 等变体随基础价走同一自证）且发布价
/// 自证通过（`cache_write == 1.25 × prompt`，相对误差 1e-9）才派生
/// 5m = cache_write、1h = 2 × prompt。自证不通过（第三方转售价）或
/// 缺价 → None（分档价未知，保持既有口径），绝不按模型名猜价。
///
/// 背景：models.dev 快照可能落后（同步超时）而没有新模型，此时
/// OpenRouter 快照的完整官方价不应因「候选未声明分档」整体失效。
fn per_million(rate: &Option<Decimal>) -> Option<Decimal> {
    rate.as_ref().and_then(|v| v.checked_mul_pow10(6))
}

fn openrouter_cache_write_tiers(e: &crate::openrouter::SnapshotEntry) -> Option<CacheWriteTiers> {
    if e.id.split_once('/').map(|(p, _)| p) != Some("anthropic") {
        return None;
    }
    // 自证基准取 prompt（OpenRouter 侧的输入价）；换算后回到 USD/百万。
    anthropic_derived_tiers(per_million(&e.prompt), per_million(&e.cache_write))
}

/// N18：某层分档价合法性（非法值 → 整条候选拒绝，与其他单价同规则）。
fn rates_tiers_invalid(rates: &PriceRates) -> bool {
    rates
        .cache_write_tiers
        .as_ref()
        .is_some_and(|tw| tier_rate_invalid(&tw.five_min) || tier_rate_invalid(&tw.one_hour))
}

fn price_plan_invalid(plan: &PricePlan) -> bool {
    invalid_rate(&plan.base).is_some()
        || rates_tiers_invalid(&plan.base)
        || plan
            .segments
            .iter()
            .any(|sg| invalid_rate(&sg.prices).is_some() || rates_tiers_invalid(&sg.prices))
        || plan.schedules.iter().any(|sc| {
            invalid_rate(&sc.prices).is_some()
                || rates_tiers_invalid(&sc.prices)
                || sc
                    .periods
                    .iter()
                    .any(|p| invalid_rate(&p.prices).is_some() || rates_tiers_invalid(&p.prices))
                || sc
                    .segments
                    .iter()
                    .any(|sg| invalid_rate(&sg.prices).is_some() || rates_tiers_invalid(&sg.prices))
        })
}

/// F05：索引条目 → 完整计划——plan 与旧扁平字段统一归一，恢复入口先
/// 归一、再校验（price_plan_invalid）、再入库，不留未校验的恢复通道。
fn index_entry_plan(e: &IndexEntry) -> PricePlan {
    e.plan.clone().unwrap_or_else(|| PricePlan {
        base: PriceRates::from_options(
            e.input.clone(),
            e.output.clone(),
            e.cache_write.clone(),
            e.cache_read.clone(),
        ),
        ..Default::default()
    })
}

/// SameAsInput 白名单：仅 cache_read 可声明沿用输入价。
fn same_as_input_violation(r: &PriceRates) -> Option<&'static str> {
    for (comp, spec, allowed) in [
        ("input", &r.input, false),
        ("output", &r.output, false),
        ("cache_write", &r.cache_write, false),
        ("cache_read", &r.cache_read, true),
    ] {
        if *spec == RateSpec::SameAsInput && !allowed {
            return Some(comp);
        }
    }
    None
}

/// 选择唯一满足 min <= basis < max 的分段（不做最近档位猜测）。
pub fn select_segment(plan: &PricePlan, basis_value: u64) -> Option<&PriceSegment> {
    select_segment_in(&plan.segments, basis_value)
}

/// 在给定分段集合中选择唯一命中段（Task 4A：时间规则可自带分段）。
fn select_segment_in(segments: &[PriceSegment], basis_value: u64) -> Option<&PriceSegment> {
    segments
        .iter()
        .find(|s| basis_value >= s.min_tokens && s.max_tokens.is_none_or(|m| basis_value < m))
}

/// 逐字段执行"分段显式值 > 时间规则值 > 基础值"（Task 4A 加入时间层）。
/// RateSpec 语义：Unknown 才回退下一层；Fixed(0)/SameAsInput 都是显式声明。
///
/// N18：缓存写分档价走同一层级——第一层**显式声明**分档的层胜出
/// （段内单档 Unknown 同样算该层声明：缺档由调用方按未知处理，不得
/// 跨层拼齐两档）；全部层未声明 → `Undeclared`。
///
/// 关键约束：某层**显式改写了写入单价**（`cache_write != Unknown`）却没有
/// 分档依据时，不得回退到下一层的分档价——写入价结构已变（如高档
/// input=6、cache_write=9），用基础层 3.75/6.0 的比率计费会伪装成完整。
/// 该层没有分档依据 → `BlockedByWriteOverride`；只有该层未改写写入价
/// （Unknown = 沿用下一层）时才允许回退。
pub fn effective_rates(
    plan: &PricePlan,
    schedule_prices: Option<&PriceRates>,
    selected: Option<&PriceSegment>,
) -> EffectiveRates {
    let seg = selected.map(|s| &s.prices);
    let time = schedule_prices;
    let layer = |seg_v: RateSpec, time_v: RateSpec, base_v: RateSpec| -> RateSpec {
        seg_v.or_explicit(time_v).or_explicit(base_v)
    };
    let tiers = pick_cache_write_tiers(seg, time, plan.base.cache_write_tiers.clone());
    EffectiveRates {
        rates: PriceRates {
            input: layer(
                seg.map(|s| s.input.clone()).unwrap_or_default(),
                time.map(|r| r.input.clone()).unwrap_or_default(),
                plan.base.input.clone(),
            ),
            output: layer(
                seg.map(|s| s.output.clone()).unwrap_or_default(),
                time.map(|r| r.output.clone()).unwrap_or_default(),
                plan.base.output.clone(),
            ),
            cache_write: layer(
                seg.map(|s| s.cache_write.clone()).unwrap_or_default(),
                time.map(|r| r.cache_write.clone()).unwrap_or_default(),
                plan.base.cache_write.clone(),
            ),
            cache_read: layer(
                seg.map(|s| s.cache_read.clone()).unwrap_or_default(),
                time.map(|r| r.cache_read.clone()).unwrap_or_default(),
                plan.base.cache_read.clone(),
            ),
            cache_write_tiers: tiers.declared_tiers(),
        },
        tiers,
    }
}

/// N18：`effective_rates` 的返回体——四类单价 + 分档价解析结果。
#[derive(Debug, Clone, PartialEq)]
pub struct EffectiveRates {
    pub rates: PriceRates,
    pub tiers: TierResolution,
}

/// N18：缓存写分档价的解析结果——**必须区分**「上层改写写入价后阻断了
/// 分档价」与「整个候选从未声明分档价」：前者说明该层给出了自己的写入
/// 单价（事件分档未知时仍可按它估算并标记不完整），后者只是沿用候选
/// 既有合并价口径（保持既有兼容：complete=true、无估算标志）。
#[derive(Debug, Clone, PartialEq)]
pub enum TierResolution {
    /// 某层显式声明了分档价（`Some` 两档齐全或层内缺档 = Unknown 档）。
    Declared(Option<CacheWriteTiers>),
    /// 某层显式改写了写入单价但没有分档依据——分档价未知，但该层的
    /// 合并写入价本身就是有效估算依据。
    BlockedByWriteOverride,
    /// 全部层都未声明分档价。
    Undeclared,
}

impl TierResolution {
    pub fn declared_tiers(&self) -> Option<CacheWriteTiers> {
        match self {
            TierResolution::Declared(t) => t.clone(),
            _ => None,
        }
    }

    /// 事件分档未知时，合并写价是否构成「按合并价估算」的依据：
    /// 只要候选曾经声明过分档价（含被上层阻断的情形）就算；从未声明
    /// 则保持既有兼容口径（不标估算）。
    pub fn supports_merged_price_estimate(&self) -> bool {
        !matches!(self, TierResolution::Undeclared)
    }
}

/// N18：逐层取缓存写分档价——显式改写写入单价的层若没有分档依据，
/// 返回 `BlockedByWriteOverride`（不跨层借比率），否则按 seg > time > base
/// 取第一层显式声明；全部层未声明 → `Undeclared`。
fn pick_cache_write_tiers(
    seg: Option<&PriceRates>,
    time: Option<&PriceRates>,
    base: Option<CacheWriteTiers>,
) -> TierResolution {
    // 预检：**任何层**都没有声明 5m/1h 分档价 → `Undeclared`。此时即使
    // 上层显式改写了写入价，也不得判为“分档被阻断”——阻断的前提是
    // 确有下层分档价被截断（否则就是从未声明分档的候选，保持既有兼容
    // 口径：complete=true、无估算标志）。
    let any_declared = [seg, time]
        .into_iter()
        .flatten()
        .any(|r| r.cache_write_tiers.is_some())
        || base.is_some();
    if !any_declared {
        return TierResolution::Undeclared;
    }
    for layer in [seg, time] {
        let Some(rates) = layer else { continue };
        if rates.cache_write != RateSpec::Unknown {
            // 写入价已在本层改写：分档价只认本层依据；没有就是「阻断」，
            // 不得回退下层（写入价结构已变，下层比率不再适用）。
            return match &rates.cache_write_tiers {
                Some(t) => TierResolution::Declared(Some(t.clone())),
                None => TierResolution::BlockedByWriteOverride,
            };
        }
        if rates.cache_write_tiers.is_some() {
            return TierResolution::Declared(rates.cache_write_tiers.clone());
        }
    }
    match base {
        Some(t) => TierResolution::Declared(Some(t)),
        None => TierResolution::Undeclared,
    }
}

/// N18：时间规则路径的分档解析——period 与 schedule **不预合并**，逐层
/// 判断声明/阻断，避免“period 改写写入价 + schedule 分档被阻断”在
/// period/schedule 合并成单个 `PriceRates` 时丢失分档依据、被误判为
/// “从未声明”。层级顺序：seg > period > schedule > base；任一层声明
/// 分档 → `Declared`；任一层显式改写写入价（无分档）→ `Blocked`；
/// 全部层未声明 → `Undeclared`（既有兼容口径）。非命中的规则/分段根本
/// 不进入本函数，不影响当前路径。
fn rule_tier_resolution(
    seg: Option<&PriceRates>,
    sched: Option<&PriceSchedule>,
    period: Option<&SchedulePeriod>,
    base: &PriceRates,
) -> TierResolution {
    let layers = [
        seg.map(|s| (&s.cache_write, s.cache_write_tiers.as_ref())),
        period.map(|p| (&p.prices.cache_write, p.prices.cache_write_tiers.as_ref())),
        sched.map(|s| (&s.prices.cache_write, s.prices.cache_write_tiers.as_ref())),
    ];
    // 预检：全部层都未声明分档 → Undeclared（即使上层改写了写入价）。
    let any_declared = layers
        .iter()
        .any(|l| l.as_ref().is_some_and(|(_, t)| t.is_some()))
        || base.cache_write_tiers.is_some();
    if !any_declared {
        return TierResolution::Undeclared;
    }
    for (write, tiers) in layers.into_iter().flatten() {
        if tiers.is_some() {
            return TierResolution::Declared(tiers.cloned());
        }
        if *write != RateSpec::Unknown {
            return TierResolution::BlockedByWriteOverride;
        }
    }
    match base.cache_write_tiers.clone() {
        Some(t) => TierResolution::Declared(Some(t)),
        None => TierResolution::Undeclared,
    }
}

/// 来源标识（稳定 ID，序列化用；展示层本地化在 GUI）。
fn tier_name(tier: u8) -> &'static str {
    match tier {
        TIER_EXTERNAL => "external",
        TIER_MODELSDEV => "models.dev",
        _ => "openrouter",
    }
}

/// 并列 tie-break（Task 2A）：来源优先级 > 完整匹配 > 前缀更长 > 原始键。
fn tie_rank(e: &Entry, mode: MatchMode) -> (u8, u8, usize, &str) {
    let full = u8::from(matches!(
        mode,
        MatchMode::Full | MatchMode::FullVariantFallback
    ));
    (u8::MAX - e.tier, full, e.prefix.len(), e.display.as_str())
}

/// "HH:MM" → 当日秒数；非法返回 None。
fn parse_hhmm(s: &str) -> Option<i64> {
    let (h, m) = s.trim().split_once(':')?;
    let h: i64 = h.parse().ok()?;
    let m: i64 = m.parse().ok()?;
    if !(0..24).contains(&h) || !(0..60).contains(&m) {
        return None;
    }
    Some(h * 3600 + m * 60)
}

/// jiff Weekday → 规范化三字母标记（与外置 TOML/索引存储一致）。
fn weekday_tag(w: jiff::civil::Weekday) -> &'static str {
    use jiff::civil::Weekday::*;
    match w {
        Monday => "mon",
        Tuesday => "tue",
        Wednesday => "wed",
        Thursday => "thu",
        Friday => "fri",
        Saturday => "sat",
        Sunday => "sun",
    }
}

/// 外置 weekday 写法 → 规范化三字母；非法显式报错。
fn normalize_weekday(s: &str) -> Result<String, String> {
    let t = s.trim().to_ascii_lowercase();
    match t.as_str() {
        "mon" | "monday" => Ok("mon".into()),
        "tue" | "tuesday" => Ok("tue".into()),
        "wed" | "wednesday" => Ok("wed".into()),
        "thu" | "thursday" => Ok("thu".into()),
        "fri" | "friday" => Ok("fri".into()),
        "sat" | "saturday" => Ok("sat".into()),
        "sun" | "sunday" => Ok("sun".into()),
        other => Err(format!("非法 weekday: {other:?}")),
    }
}

/// 规则价格是否含**显式声明**（Fixed 含显式 0、SameAsInput 都算）。
/// 全 Unknown 的空规则和仅标签/时区不算声明（F02）。
/// N18：只声明 5m/1h 分档价、四类单价全缺的规则同样是「已声明规则」——
/// 否则命中的规则会被整体跳过，分档价永远不会参与计价。
fn rates_declared(r: &PriceRates) -> bool {
    r.input != RateSpec::Unknown
        || r.output != RateSpec::Unknown
        || r.cache_write != RateSpec::Unknown
        || r.cache_read != RateSpec::Unknown
        || r.cache_write_tiers.is_some()
}

/// 请求时间命中的时间规则变体（Task 4A）：每个命中规则返回
/// （规则, 命中的 period 或 None = 规则级默认价）。规则时区非法等
/// 在加载时已校验，此处防御性跳过。
/// F02：未命中任何 period 的空规则（无显式价格、当前 prompt 也未命中
/// 其分段覆盖）**整体跳过**——不能凭空成为另一套基础价参与竞争；
/// 规则级显式声明（Fixed/0/SameAsInput）或当前 basis 命中的分段覆盖
/// 才保留该规则。所有规则均不适用时返回空 → 默认计划参与。
fn matching_time_rules(
    plan: &PricePlan,
    at: jiff::Timestamp,
    basis_value: u64,
) -> Vec<(&PriceSchedule, Option<&SchedulePeriod>)> {
    let mut out = Vec::new();
    for sched in &plan.schedules {
        let tz = match sched.timezone.as_deref() {
            Some(name) => match jiff::tz::TimeZone::get(name) {
                Ok(tz) => tz,
                Err(_) => continue,
            },
            None => jiff::tz::TimeZone::UTC,
        };
        let zoned = at.to_zoned(tz);
        let tod =
            (zoned.hour() as i64) * 3600 + (zoned.minute() as i64) * 60 + (zoned.second() as i64);
        let wd = weekday_tag(zoned.weekday());
        let mut hit = false;
        for p in &sched.periods {
            if let Some(days) = &p.weekdays
                && !days.iter().any(|d| d == wd)
            {
                continue;
            }
            let (Some(start), Some(end)) = (parse_hhmm(&p.start_time), parse_hhmm(&p.end_time))
            else {
                continue;
            };
            if tod >= start && tod < end {
                out.push((sched, Some(p)));
                hit = true;
            }
        }
        if !hit {
            let declared = rates_declared(&sched.prices)
                || select_segment_in(&sched.segments, basis_value)
                    .is_some_and(|s| rates_declared(&s.prices));
            if declared {
                out.push((sched, None));
            }
        }
    }
    out
}

/// 分项单价来源（缓存读取定价解析计划 Task 5）：`fixed` = 明确数值单价；
/// `same_as_input` = 沿用同一解析层的输入价（unit_price 已是解析后的实际
/// 数值，金额仍由后端统一计算）；`unknown` = 无可用单价（缺价 ≠ 免费）；
/// `assumed_zero` = 线上来源（models.dev / OpenRouter）确实未提供该缓存
/// 分项单价，按产品规则以 0 参与估算——金额计入 0 但不冒充完整官方价
/// （与来源显式 0 的 `fixed` 免费、真缺价的 `unknown` 三者互不混淆）。
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum RateKind {
    Fixed,
    SameAsInput,
    /// T3：线上来源缺缓存价、按 0 估算（complete=false 保持不完整）。
    AssumedZero,
    #[default]
    Unknown,
}

/// 对单个候选项按本次请求条件计价（Task 2A：从 estimate 抽出，候选比较
/// 与最终计价共用同一函数，保证 breakdown 与总价同源）。
/// Task 4A：time_rule = 命中的（规则, 可选 period）；None = 默认档。
/// 单条规则整体参与计价，不从不同规则逐项拼价。
/// 三态解析顺序（计划 Task 2 Step 2）：先解析最终 input 单价，再解析
/// cache_read——`SameAsInput` 引用同一计划/分段/时间档解析出的输入价；
/// 输入价本身未知时 cache_read 保持未知（保守，不猜 0）。
fn estimate_entry(
    e: &Entry,
    basis_value: u64,
    t: &TokenCounts,
    time_rule: Option<(&PriceSchedule, Option<&SchedulePeriod>)>,
) -> CostEstimate {
    let plan = &e.plan;
    // 分段：时间规则自带分段优先，否则计划分段。
    // 时间层价格：period 价格逐字段回退到规则级价格（period ?? schedule）。
    let (selected, time_prices) = match time_rule {
        Some((sched, period)) => {
            let selected = if sched.segments.is_empty() {
                select_segment(plan, basis_value)
            } else {
                select_segment_in(&sched.segments, basis_value)
            };
            let time_prices = match period {
                Some(p) => PriceRates {
                    input: p
                        .prices
                        .input
                        .clone()
                        .or_explicit(sched.prices.input.clone()),
                    output: p
                        .prices
                        .output
                        .clone()
                        .or_explicit(sched.prices.output.clone()),
                    cache_write: p
                        .prices
                        .cache_write
                        .clone()
                        .or_explicit(sched.prices.cache_write.clone()),
                    cache_read: p
                        .prices
                        .cache_read
                        .clone()
                        .or_explicit(sched.prices.cache_read.clone()),
                    // N18：period 与 schedule 的分档层级身份必须保留——
                    // period 自己改写了写入价但没给分档时，不得借用
                    // schedule 的比率（写入价结构已在 period 层改变）；
                    // period 未改写写入价时才按 period ?? schedule 继承。
                    cache_write_tiers: if p.prices.cache_write != RateSpec::Unknown {
                        p.prices.cache_write_tiers.clone()
                    } else {
                        p.prices
                            .cache_write_tiers
                            .clone()
                            .or_else(|| sched.prices.cache_write_tiers.clone())
                    },
                },
                None => sched.prices.clone(),
            };
            (selected, Some(time_prices))
        }
        None => (select_segment(plan, basis_value), None),
    };
    // N18：四类单价仍按 seg > (period ?? schedule) > base 逐层解析；分档
    // 依据则用**未合并**的 seg/period/schedule/base 逐层解析（保留被阻断
    // 的分档依据，不因 period/schedule 预合并而丢失）。
    let effective = effective_rates(plan, time_prices.as_ref(), selected);
    let tiers_resolution = match time_rule {
        Some((sched, period)) => {
            rule_tier_resolution(selected.map(|s| &s.prices), Some(sched), period, &plan.base)
        }
        None => pick_cache_write_tiers(
            selected.map(|s| &s.prices),
            None,
            plan.base.cache_write_tiers.clone(),
        ),
    };
    let rates = effective.rates;
    // Task 5：逐分项生成明细行；cost 为各行小计之和（顺序固定，确定性的
    // 浮点求和）。未知分项仅在实际产生 token 时才标记不完整——零 token
    // 的未知分项不影响完整性（不变量 5）。
    let input_price = rates.input.resolve_direct();
    // T3（2026-11-13）：线上来源（models.dev / OpenRouter）确实未提供
    // `cache_read` / `cache_write` 基础单价时，按产品规则以 0 参与估算：
    // 金额计入 0、token 不再进 unknown，但整体保持不完整（complete=false）
    // 且行 rate_kind=assumed_zero，与来源显式 0（Fixed 免费）区分。
    // 仅作用于**线上来源**的基础合并价——外置 pricing.toml 的省略键仍是
    // 「未声明」（分层回退，全部未声明 = 未知）；输入/输出价缺失、整个
    // 模型无匹配、非法价、溢出与分档缺档（N18）都不套用本规则。
    let online_source = e.tier == TIER_MODELSDEV || e.tier == TIER_OPENROUTER;
    // 分项单价解析：Fixed → (数值, fixed)；cache_read 的 SameAsInput →
    // (输入价, same_as_input)；线上来源缺失的缓存合并价（cache_read 与
    // cache_write 基础价）→ (0, assumed_zero)；其余一律未知（非 cache_read
    // 的 SameAsInput 在加载校验已被拒绝，这里防御性视为未知）。
    // `allow_assumed_zero` 只对合并价解析传 true——分档档位（five/one）
    // 缺价保持 N18 口径（缺档进 unknown，不得按 0 冒充档位价）。
    // 返回第三位 = 该分项是否按 0 估算（调用方按**实际产生 token** 决定
    // 是否把估算计入披露/完整性——零 token 的缺价分项不影响完整性）。
    let resolve = |spec: RateSpec,
                   is_cache_read: bool,
                   allow_assumed_zero: bool|
     -> (Option<Decimal>, RateKind, bool) {
        match spec {
            RateSpec::Fixed(v) => (Some(v), RateKind::Fixed, false),
            RateSpec::SameAsInput if is_cache_read => match &input_price {
                Some(p) => (Some(p.clone()), RateKind::SameAsInput, false),
                None => (None, RateKind::Unknown, false),
            },
            RateSpec::Unknown if online_source && allow_assumed_zero => {
                (Some(Decimal::ZERO), RateKind::AssumedZero, true)
            }
            _ => (None, RateKind::Unknown, false),
        }
    };
    let mut cost = Decimal::ZERO;
    let mut complete = true;
    let mut unknown = TokenCounts::default();
    let mut lines = Vec::with_capacity(4);
    // N18：可信分档 + 候选声明（完整）分档价 → 写入拆两行（5m/1h），不再
    // 输出合并行；可信分档但候选没有可用分档价 → 写入整体按未知（不猜
    // 档、不用总单价冒充）；分档未知 + 候选声明分档价 → 写入按总量单价
    // 估算并标示（complete=false，cache_write_split_estimated=true）。
    // 复核六轮：分档价的「解析结果」区分声明/阻断/未声明——
    // - 声明（含上层未改写时的继承）→ 按两档计价（缺档进 unknown）；
    // - 阻断（上层改写写入价但无分档依据）或未声明 → 合并行；事件分档
    //   未知且合并写价实际计入金额时，按合并价估算并标示；未声明保持
    //   既有兼容口径（complete=true、无估算标志）。
    let tiers = tiers_resolution.declared_tiers();
    let five_price = tiers
        .as_ref()
        .map(|tw| tw.five_min.clone())
        .map(|s| resolve(s, false, false));
    let one_price = tiers
        .as_ref()
        .map(|tw| tw.one_hour.clone())
        .map(|s| resolve(s, false, false));
    let split_known = t.cache_write_split_known && t.cache_write > 0;
    let mut split_estimated = false;
    let (input_price, input_kind, _) = resolve(rates.input, false, false);
    push_cost_line(
        &mut cost,
        &mut complete,
        &mut lines,
        CostLineKind::Input,
        t.input,
        input_price.clone(),
        input_kind,
        &mut unknown.input,
    );
    let (output_price, output_kind, _) = resolve(rates.output, false, false);
    push_cost_line(
        &mut cost,
        &mut complete,
        &mut lines,
        CostLineKind::Output,
        t.output,
        output_price,
        output_kind,
        &mut unknown.output,
    );
    if split_known {
        match tiers {
            Some(_) => {
                // 候选声明了分档（哪怕缺一档）：两档各自计价，缺档进 unknown
                // ——不得用总量单价冒充，也不得跨层拼齐。
                let (w5p, w5k, _) = five_price.unwrap();
                push_cost_line(
                    &mut cost,
                    &mut complete,
                    &mut lines,
                    CostLineKind::CacheWrite5m,
                    t.cache_write_5m,
                    w5p,
                    w5k,
                    &mut unknown.cache_write,
                );
                let (w1p, w1k, _) = one_price.unwrap();
                push_cost_line(
                    &mut cost,
                    &mut complete,
                    &mut lines,
                    CostLineKind::CacheWrite1h,
                    t.cache_write_1h,
                    w1p,
                    w1k,
                    &mut unknown.cache_write,
                );
            }
            None => {
                // 分档价不可用（被上层阻断或全部层未声明）：N18 契约——不得
                // 用合并价冒充分档价。T1/T3 边界：候选**有**合并写价（Fixed，
                // 含被阻断情形）= 网站有缓存价，只是缺分档 → 写 token 记未
                // 计价，不按 0；候选**连合并写价都没有**（Unknown）才是线上
                // 确实未提供任何缓存写单价 → 按 0 估算（T3）。
                let (wp, wk, _) = match rates.cache_write {
                    RateSpec::Fixed(_) => (None, RateKind::Unknown, false),
                    _ if online_source && t.cache_write > 0 => {
                        (Some(Decimal::ZERO), RateKind::AssumedZero, true)
                    }
                    _ => (None, RateKind::Unknown, false),
                };
                push_cost_line(
                    &mut cost,
                    &mut complete,
                    &mut lines,
                    CostLineKind::CacheWrite,
                    t.cache_write,
                    wp,
                    wk,
                    &mut unknown.cache_write,
                );
            }
        }
    } else {
        let (wp, wk, _) = resolve(rates.cache_write, false, t.cache_write > 0);
        let write_priced = push_cost_line(
            &mut cost,
            &mut complete,
            &mut lines,
            CostLineKind::CacheWrite,
            t.cache_write,
            wp,
            wk,
            &mut unknown.cache_write,
        );
        // 候选声明过分档价（声明或被上层阻断）而事件分档未知：**只有合并
        // 写价确实计入金额**才是「按合并价估算」。合并写价缺失或金额溢出
        // 时写 token 是未计价，不得声称已估算（unknown>0、标志=false）。
        // 合并价显式 0 是合法正例：priced=true、估算成立、金额为 0。
        // 整个候选从未声明分档价 → 保持既有兼容口径（complete=true、无标志）。
        if tiers_resolution.supports_merged_price_estimate() && t.cache_write > 0 && write_priced {
            split_estimated = true;
            complete = false;
        }
    }
    let (read_price, read_kind, _) = resolve(rates.cache_read, true, t.cache_read > 0);
    push_cost_line(
        &mut cost,
        &mut complete,
        &mut lines,
        CostLineKind::CacheRead,
        t.cache_read,
        read_price,
        read_kind,
        &mut unknown.cache_read,
    );
    // T3：线上缺失缓存价按 0 估算——**只有实际产生 token 的**按 0 分项才
    // 把估算计入披露并置不完整（零 token 的缺价分项不影响完整性，不变量 5；
    // 否则完整候选会因一个未使用的缺价键被误判为不完整）。
    let assumed_zero_tokens = lines
        .iter()
        .any(|l| l.rate_kind == RateKind::AssumedZero && l.tokens > 0);
    if assumed_zero_tokens {
        complete = false;
    }
    CostEstimate {
        cost,
        unknown,
        complete,
        matched: None,
        basis_value,
        // 未声明 basis 的计划按规范口径即 prompt_tokens（Task 4 数据模型）。
        basis: Some(plan.basis.unwrap_or(PricingBasis::PromptTokens)),
        segment_label: selected.and_then(|s| s.label.clone()),
        lines,
        excluded_candidate_warning: None,
        excluded_incomplete_schedules: 0,
        cache_write_split_estimated: split_estimated,
        cache_price_zero_estimated: assumed_zero_tokens,
    }
}

/// N18：单个计价分项行——已计价计入 cost；缺价/溢出按 unknown 保留并
/// 标 incomplete（与原 estimate_entry 行为逐字段一致，仅为分档拆行复用）。
/// 返回该行是否**实际计入金额**（用于区分「按合并价估算」与「未计价」）。
#[allow(clippy::too_many_arguments)]
fn push_cost_line(
    cost: &mut Decimal,
    complete: &mut bool,
    lines: &mut Vec<CostLine>,
    kind: CostLineKind,
    tokens: u64,
    price: Option<Decimal>,
    rate_kind: RateKind,
    unknown_slot: &mut u64,
) -> bool {
    match price {
        Some(p) => {
            // F04：将 token 与单价相乘及 USD/M 的指数位移合并，再检查范围。
            let priced = Decimal::from(tokens)
                .checked_mul_scaled(&p, -6)
                .and_then(|subtotal| {
                    subtotal.validate_output_bounds().ok()?;
                    let summed = cost.checked_add(&subtotal)?;
                    summed.validate_output_bounds().ok()?;
                    Some((subtotal, summed))
                });
            if let Some((subtotal, summed)) = priced {
                *cost = summed;
                lines.push(CostLine {
                    kind,
                    tokens,
                    unit_price: Some(p),
                    subtotal,
                    priced: true,
                    rate_kind,
                    overflow: false,
                });
                true
            } else {
                if tokens > 0 {
                    *complete = false;
                    // N18：多档未计价必须受检累计——5m 溢出后再遇 1h 缺价
                    // 不得用后者覆盖前者；溢出上限按 u64::MAX 保守保留。
                    *unknown_slot = unknown_slot.checked_add(tokens).unwrap_or(u64::MAX);
                }
                lines.push(CostLine {
                    kind,
                    tokens,
                    unit_price: Some(p),
                    subtotal: Decimal::ZERO,
                    priced: false,
                    rate_kind,
                    overflow: true,
                });
                false
            }
        }
        None => {
            if tokens > 0 {
                *complete = false;
                *unknown_slot = unknown_slot.checked_add(tokens).unwrap_or(u64::MAX);
            }
            lines.push(CostLine {
                kind,
                tokens,
                unit_price: None,
                subtotal: Decimal::ZERO,
                priced: false,
                rate_kind: RateKind::Unknown,
                overflow: false,
            });
            false
        }
    }
}

#[derive(Debug, Clone)]
pub struct ModelPrice {
    pub plan: PricePlan,
}

/// 候选匹配方式（Task 2A）：完整匹配优先于前缀；variant 回退必须显式标记。
#[derive(Debug, Clone, Copy, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum MatchMode {
    /// 完整匹配（键含 variant 时要求与查询完全一致）。
    Full,
    /// 完整匹配 + variant 回退：条目无 variant，查询 variant 被舍弃。
    FullVariantFallback,
    /// 有边界前缀匹配（条目 variant 与查询一致）。
    Prefix,
    /// 有边界前缀匹配 + variant 回退。
    PrefixVariantFallback,
}

/// 请求最终命中的候选元数据（Task 2A）：可序列化，供 breakdown/日志解释
/// "选的是谁、从哪来、怎么匹配、为何是它"。
#[derive(Debug, Clone, PartialEq, serde::Serialize, serde::Deserialize)]
pub struct MatchedCandidate {
    /// 原始完整模型键（来源侧写法，如 `nano-gpt/qwen/qwen3.8-27b:thinking`）。
    pub raw_key: String,
    /// 渠道：原始键第一个 `/` 之前的部分；无斜杠 = None。
    pub channel: Option<String>,
    /// 来源：external / models.dev / openrouter。
    pub source: String,
    /// 命中的归一化匹配键（末段）。
    pub matched_key: String,
    /// 匹配方式。
    pub match_mode: MatchMode,
    /// 候选总数（同一末段键参与比价的条目数）。
    pub candidate_count: usize,
    /// 选择原因：本请求条件下候选中最高费用（保守估算）。
    pub reason: String,
    /// 命中的峰谷时间档标签（Task 4A；None = 未命中/无时间规则）。
    pub schedule_label: Option<String>,
    /// 命中时间档的规则时区（Task 4A）。
    pub schedule_timezone: Option<String>,
    /// 参与裁决的请求时间（Task 4A：历史事件时间，RFC3339）。
    pub request_at: Option<String>,
    // ── 两阶段候选选择诊断（缓存读取定价解析计划 Task 4）──────────
    /// 完整候选数（实际产生 token 的分项都有可解析价格）。
    #[serde(default)]
    pub complete_candidate_count: usize,
    /// 不完整候选数（含被排除者与未排除者）。
    #[serde(default)]
    pub incomplete_candidate_count: usize,
    /// 被排除未参与主估算的不完整候选数（> 0 时 breakdown 附带提示）。
    #[serde(default)]
    pub incomplete_candidates_excluded: usize,
}

/// 单个分项的费用明细行（Task 5）：token 数、单价与小计同源，
/// `priced = false` 表示该分项无最终单价（token 进 unknown，不按 0 计费）。
/// rate_kind 区分 fixed / same_as_input（单价已解析为实际数值）/ unknown。
#[derive(Debug, Clone, PartialEq, serde::Serialize, serde::Deserialize)]
pub struct CostLine {
    pub kind: CostLineKind,
    #[serde(with = "crate::bigint::serde_u64")]
    pub tokens: u64,
    /// USD / 百万 token；None = 该分项缺价。
    pub unit_price: Option<Decimal>,
    /// tokens × unit_price / 1e6（未计价时为 0，不计入总价）。
    pub subtotal: Decimal,
    pub priced: bool,
    /// 单价来源（三态语义；unknown + priced=false = 缺价，不得显示为免费）。
    #[serde(default)]
    pub rate_kind: RateKind,
    /// 修复后复核 F04：单价合法但 token × 单价超出 f64 表示范围——
    /// 该分项不计金额、token 保留为未计价，前端据此刻画"金额超出可
    /// 表示范围"，不得夹成 0 或伪装 complete=true。
    #[serde(default)]
    pub overflow: bool,
}

/// 四类计价分项。
#[derive(Debug, Clone, Copy, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum CostLineKind {
    Input,
    Output,
    CacheWrite,
    CacheRead,
    /// N18：可信分档事件把写入拆成两行（5m/1h），不再输出合并 CacheWrite 行。
    #[serde(rename = "cache_write_5m")]
    CacheWrite5m,
    #[serde(rename = "cache_write_1h")]
    CacheWrite1h,
}

/// 分项计价结果（B3）：cost 为已计价分项小计；unknown 记录无法计价分项的
/// token（缺价格 ≠ 0 价格）；complete = false 表示部分计价。
/// Task 2A：含 `Vec` 元数据后从 Copy 改为 Clone。
/// Task 5：请求级 breakdown——basis 值/依据、命中分段、四行明细与
/// 候选元数据随同一结果返回；聚合与明细复用，前端不重算。
#[derive(Debug, Clone, Default, PartialEq)]
pub struct CostEstimate {
    pub cost: Decimal,
    pub unknown: TokenCounts,
    pub complete: bool,
    /// 最终命中候选（None = 理论上不出现：estimate 返回 None 表示未收录）。
    pub matched: Option<MatchedCandidate>,
    /// 档位选择的依据值（prompt_tokens = input + cache_write + cache_read）。
    pub basis_value: u64,
    /// 计价依据（None = 未声明，按 prompt_tokens 理解）。
    pub basis: Option<PricingBasis>,
    /// 命中分段的标签（None = 未命中分段/无分段 → 基础价）。
    pub segment_label: Option<String>,
    /// 四类分项明细（顺序固定 input/output/cache_write/cache_read）。
    pub lines: Vec<CostLine>,
    /// 完整候选胜出但存在被排除的不完整候选时的结构化提示——这不是
    /// 所选公式的 unknown_tokens，而是"其他候选缺少价格、未参与主估算"
    /// 的不确定性提示（结果不声称是所有渠道的严格上界）。
    pub excluded_candidate_warning: Option<String>,
    /// R02（候选内时间规则诊断）：最终选中的规则为完整时，同候选内被
    /// 排除的**不完整时间规则**数（已知小计可能虚高）。与渠道候选计数
    /// 单位无关，不冒充 candidate_count。
    pub excluded_incomplete_schedules: usize,
    /// N18：事件可信分档缺失（旧日志/源日志已删）而候选声明了分档价——
    /// 写费按写入总量单价**估算**，不得当作完整精确费用（complete=false）。
    pub cache_write_split_estimated: bool,
    /// T3（2026-11-13）：线上来源（models.dev / OpenRouter）未提供缓存分项
    /// 单价，已按产品规则以 0 参与估算——金额计入 0、token 不进 unknown，
    /// 但 complete=false（不冒充完整官方价）。前端费用明细按行展示
    /// 「缺失缓存价按 0 估算」。
    pub cache_price_zero_estimated: bool,
}

impl CostEstimate {
    /// v0.9.2 第四轮复核：本估算是否**实际覆盖了任何使用中的 token**。
    ///
    /// `Some(estimate)` 只表示找到了候选，不表示有费用依据：候选可能只
    /// 提供未使用分项的单价，全部实际用量仍在 `unknown`。只有实际用量
    /// 大于 0、且并非全部落在 unknown 时才算有依据——零元费率覆盖了
    /// 实际用量同样算依据（金额 0 不等于无依据）；零 token 的未使用分项
    /// 既不制造已知小计，也不制造缺价。
    pub fn covers_used_tokens(&self, used: &TokenCounts) -> bool {
        let total = used.total_u128();
        total > 0 && self.unknown.total_u128() < total
    }
}

/// GUI 悬浮对照用：该前缀在 OpenRouter 层的价格（无对应模型则 None）。
#[derive(Debug, Clone, Serialize)]
pub struct OpenRouterPrice {
    /// SF07：对照价保留三态 RateSpec——缺失分项 = Unknown（null），
    /// 显式 0 = 免费；不得把缺失压成 0 冒充免费，也不压平 SameAsInput。
    pub input: RateSpec,
    pub output: RateSpec,
    pub cache_write: RateSpec,
    pub cache_read: RateSpec,
    pub name: Option<String>,
}

/// GUI 设置页展示用条目（含来源与显示名）。
/// Task 8：携带完整 PricePlan 视图——计价依据、上下文分段、峰谷时间规则；
/// 四类单价 Option 化区分"未知"与显式 0（缺失分项显示"未知"，0 显示 $0）。
#[derive(Debug, Clone, Serialize)]
pub struct PricingEntry {
    /// 原始完整模型键（展示用）。
    pub prefix: String,
    pub name: Option<String>,
    /// 渠道：原始键第一个 `/` 之前的部分；无斜杠 = None。
    pub channel: Option<String>,
    /// SF07：四类基础单价保留三态 RateSpec——Fixed(0) = 免费、
    /// Unknown = 未知、cache_read SameAsInput = 沿用输入价（随分段/时间
    /// 规则解析）；不再压平成 Option<Decimal>。
    pub input: RateSpec,
    pub output: RateSpec,
    pub cache_write: RateSpec,
    pub cache_read: RateSpec,
    /// SF07（原 incomplete 更名）：**基础**费率可解析性——任一基础分项
    /// Unknown，或 cache_read 声明 SameAsInput 但基础输入价 Unknown
    /// （依赖未定）。不描述"任意请求都会完整"（以实际 breakdown 为准）。
    pub base_incomplete: bool,
    pub source: &'static str,
    /// 计价依据（None = 未声明，按 prompt_tokens 理解）。
    pub basis: Option<PricingBasis>,
    /// 上下文分段（规范 [min, max)）。
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub segments: Vec<PriceSegment>,
    /// 峰谷时间规则。
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub schedules: Vec<PriceSchedule>,
    /// 有分段或时间规则（前端据此渲染档位展开）。
    pub has_tiered_pricing: bool,
    /// 同前缀 OpenRouter 条目价格；None = OpenRouter 无对应模型。
    pub openrouter: Option<OpenRouterPrice>,
}

/// 外置 pricing.toml 的反序列化结构。
#[derive(Debug, Default, serde::Deserialize)]
struct ExternalFile {
    #[serde(default)]
    model: Vec<ExternalModel>,
    /// 语义策略（缓存读取定价解析计划 Task 3）：只改写匹配候选缺失的
    /// cache_read 声明，不生成新候选、不覆盖明确数值。
    #[serde(default)]
    model_policy: Vec<ExternalModelPolicy>,
}

/// `[[model_policy]]`：对末段匹配的候选（可选 channel/source 限定）的
/// Unknown cache_read 显式声明沿用输入价。
#[derive(Debug, Default, serde::Deserialize)]
struct ExternalModelPolicy {
    prefix: String,
    /// 渠道限定（display 第一个 `/` 之前）；省略 = 匹配所有同末段候选。
    #[serde(default)]
    channel: Option<String>,
    /// 来源限定：external / models.dev / openrouter。
    #[serde(default)]
    source: Option<String>,
    /// 当前仅支持 "same_as_input"；其他值显式告警并忽略该策略。
    #[serde(default)]
    cache_read: Option<String>,
}

/// Task 4：四类价格字段可选——区分"未填写"（None，沿用/未知）与显式 0（免费）。
#[derive(Debug, Default, serde::Deserialize)]
struct ExternalModel {
    prefix: String,
    /// 计价依据：prompt_tokens（默认）| input_tokens | output_tokens |
    /// total_tokens。当前版本只实现 prompt_tokens，其余显式拒绝（不静默
    /// 改变计价含义）。
    #[serde(default)]
    basis: Option<String>,
    /// 档位应用方式：whole_request（默认）。marginal 等留作将来扩展。
    #[serde(default)]
    application: Option<String>,
    #[serde(default)]
    input: Option<RawTomlRate>,
    #[serde(default)]
    output: Option<RawTomlRate>,
    #[serde(default)]
    cache_write: Option<RawTomlRate>,
    #[serde(default)]
    cache_read: Option<RawTomlRate>,
    /// N18：缓存写分档价（可单独给出；缺档 = Unknown → 可信分档估算不完整）。
    #[serde(default)]
    cache_write_5m: Option<RawTomlRate>,
    #[serde(default)]
    cache_write_1h: Option<RawTomlRate>,
    #[serde(default)]
    segment: Vec<ExternalSegment>,
    /// Task 4A：峰谷时间规则。Task 4 阶段仅解析——含时间规则的条目整条
    /// 忽略并给出诊断，避免用户误以为自定义价格已生效。
    #[serde(default)]
    schedule: Vec<ExternalSchedule>,
}

#[derive(Debug, Default, serde::Deserialize)]
struct ExternalSegment {
    #[serde(default)]
    label: Option<String>,
    min_tokens: u64,
    #[serde(default)]
    max_tokens: Option<u64>,
    #[serde(default)]
    basis: Option<String>,
    #[serde(default)]
    application: Option<String>,
    #[serde(default)]
    input: Option<RawTomlRate>,
    #[serde(default)]
    output: Option<RawTomlRate>,
    #[serde(default)]
    cache_write: Option<RawTomlRate>,
    #[serde(default)]
    cache_read: Option<RawTomlRate>,
    /// N18：缓存写分档价（两键都 Unknown = 该层未声明分档）。
    #[serde(default)]
    cache_write_5m: Option<RawTomlRate>,
    #[serde(default)]
    cache_write_1h: Option<RawTomlRate>,
}

/// 外置峰谷时间规则（Task 4A）。
#[derive(Debug, Default, serde::Deserialize)]
struct ExternalSchedule {
    #[serde(default)]
    label: Option<String>,
    /// IANA 时区名（如 "Asia/Shanghai"）；缺省 = UTC。
    #[serde(default)]
    timezone: Option<String>,
    #[serde(default)]
    period: Vec<ExternalPeriod>,
    /// 规则级价格覆盖（period 未给价时沿用）。
    #[serde(default)]
    input: Option<RawTomlRate>,
    #[serde(default)]
    output: Option<RawTomlRate>,
    #[serde(default)]
    cache_write: Option<RawTomlRate>,
    #[serde(default)]
    cache_read: Option<RawTomlRate>,
    /// N18：缓存写分档价（两键都 Unknown = 该层未声明分档）。
    #[serde(default)]
    cache_write_5m: Option<RawTomlRate>,
    #[serde(default)]
    cache_write_1h: Option<RawTomlRate>,
    /// 规则内可选上下文分段（Task 4A）。
    #[serde(default)]
    segment: Vec<ExternalSegment>,
}

/// 外置一段时间窗口 + 价格覆盖（Task 4A）。
#[derive(Debug, Default, serde::Deserialize)]
struct ExternalPeriod {
    /// "HH:MM"（本地规则时区），左闭右开 [start, end)。
    start_time: String,
    end_time: String,
    /// 可选星期限制（如 ["mon","tue"]）；缺省 = 每天。
    #[serde(default)]
    weekdays: Option<Vec<String>>,
    #[serde(default)]
    input: Option<RawTomlRate>,
    #[serde(default)]
    output: Option<RawTomlRate>,
    #[serde(default)]
    cache_write: Option<RawTomlRate>,
    #[serde(default)]
    cache_read: Option<RawTomlRate>,
    /// N18：时段级缓存写分档价。
    #[serde(default)]
    cache_write_5m: Option<RawTomlRate>,
    #[serde(default)]
    cache_write_1h: Option<RawTomlRate>,
}

// 先仅接收 TOML 语法节点与字节范围，价格不从浮点访问器取值。
type RawTomlRate = toml::Spanned<serde::de::IgnoredAny>;

fn external_rate(text: &str, value: &Option<RawTomlRate>, field: &str) -> Result<RateSpec, String> {
    let Some(value) = value else {
        return Ok(RateSpec::Unknown);
    };
    let raw = text
        .get(value.span())
        .ok_or_else(|| format!("价格位置无效: {field}"))?;
    let parsed = if raw.starts_with(['"', '\'']) {
        #[derive(Deserialize)]
        struct StringLiteral {
            value: String,
        }
        let value = toml::from_str::<StringLiteral>(&format!("value = {raw}"))
            .map_err(|e| format!("分项 {field} 价格非法: {e}"))?
            .value;
        if value == "same_as_input" {
            return Ok(RateSpec::SameAsInput);
        }
        Decimal::parse_legacy_input(&value)
    } else {
        Decimal::parse_raw_toml_number(raw)
    };
    parsed
        .map(RateSpec::Fixed)
        .map_err(|e| format!("分项 {field} 价格非法: {e}"))
}

macro_rules! external_rates_impl {
    ($($ty:ty),+) => {$(
        impl $ty {
            fn rates(&self, text: &str) -> Result<PriceRates, String> {
                let prices = PriceRates {
                    input: external_rate(text, &self.input, "input")?,
                    output: external_rate(text, &self.output, "output")?,
                    cache_write: external_rate(text, &self.cache_write, "cache_write")?,
                    cache_read: external_rate(text, &self.cache_read, "cache_read")?,
                    cache_write_tiers: external_tiers(
                        external_rate(text, &self.cache_write_5m, "cache_write_5m")?,
                        external_rate(text, &self.cache_write_1h, "cache_write_1h")?,
                    ),
                };
                if let Some((field, value)) = invalid_rate(&prices) {
                    return Err(format!("分项 {field} 价格非法（须为有限非负）: {value}"));
                }
                if rates_tiers_invalid(&prices) {
                    return Err("缓存写分档价非法（须为有限非负数字；分档不支持 same_as_input）".into());
                }
                Ok(prices)
            }
        }
    )+};
}
external_rates_impl!(
    ExternalModel,
    ExternalSegment,
    ExternalSchedule,
    ExternalPeriod
);

/// 支持的计价依据/应用方式白名单（Task 4：未知值显式拒绝）。
fn parse_external_basis(s: Option<&str>) -> Result<Option<PricingBasis>, String> {
    match s {
        None | Some("prompt_tokens") => Ok(Some(PricingBasis::PromptTokens)),
        Some(other) => Err(format!(
            "不支持的 basis: {other:?}（当前支持 prompt_tokens）"
        )),
    }
}

fn parse_external_application(s: Option<&str>) -> Result<Option<PricingApplication>, String> {
    match s {
        None | Some("whole_request") => Ok(Some(PricingApplication::WholeRequest)),
        Some(other) => Err(format!(
            "不支持的 application: {other:?}（当前支持 whole_request）"
        )),
    }
}

/// 外置分段 → PriceSegment（basis/application 必须与条目一致）。
/// N18：外置源分档价构造——两键都 Unknown = 该层未声明（None）；
/// 任一键显式给出 = 该层声明分档（缺档 = Unknown）。
fn external_tiers(five_min: RateSpec, one_hour: RateSpec) -> Option<CacheWriteTiers> {
    if matches!(five_min, RateSpec::Unknown) && matches!(one_hour, RateSpec::Unknown) {
        return None;
    }
    Some(CacheWriteTiers { five_min, one_hour })
}

fn external_segment(
    s: &ExternalSegment,
    text: &str,
    basis: Option<PricingBasis>,
    application: Option<PricingApplication>,
) -> Result<PriceSegment, String> {
    let seg_basis = parse_external_basis(s.basis.as_deref())?;
    if seg_basis.is_some() && seg_basis != basis {
        return Err(format!(
            "分段 {} 的 basis 与条目不一致（{:?} vs {:?}）",
            s.min_tokens, s.basis, s.basis
        ));
    }
    let seg_application = parse_external_application(s.application.as_deref())?;
    if seg_application.is_some() && seg_application != application {
        return Err(format!(
            "分段 {} 的 application 与条目不一致（{:?} vs {:?}）",
            s.min_tokens, s.application, s.application
        ));
    }
    Ok(PriceSegment {
        label: s.label.clone(),
        min_tokens: s.min_tokens,
        max_tokens: s.max_tokens,
        prices: s.rates(text)?,
    })
}

/// 外置时间规则 → PriceSchedule（Task 4A）：时区、HH:MM 窗口、星期与
/// 价格合法性在此校验；非法规则整体跳过（调用方给诊断），不猜测价格。
fn external_schedule_plan(
    s: &ExternalSchedule,
    text: &str,
    basis: Option<PricingBasis>,
    application: Option<PricingApplication>,
) -> Result<PriceSchedule, String> {
    if let Some(name) = &s.timezone {
        jiff::tz::TimeZone::get(name).map_err(|e| format!("时间规则时区非法 {name:?}: {e}"))?;
    }
    let mut periods = Vec::with_capacity(s.period.len());
    for p in &s.period {
        let start = parse_hhmm(&p.start_time)
            .ok_or_else(|| format!("时间窗 start_time 非法: {:?}", p.start_time))?;
        let end = parse_hhmm(&p.end_time)
            .ok_or_else(|| format!("时间窗 end_time 非法: {:?}", p.end_time))?;
        if start >= end {
            return Err(format!(
                "时间窗 [{}, {}) 非法（须 start < end，同日窗口）",
                p.start_time, p.end_time
            ));
        }
        let weekdays = p
            .weekdays
            .as_ref()
            .map(|days| {
                days.iter()
                    .map(|d| normalize_weekday(d))
                    .collect::<Result<Vec<_>, _>>()
            })
            .transpose()?;
        periods.push(SchedulePeriod {
            label: None,
            start_time: p.start_time.clone(),
            end_time: p.end_time.clone(),
            weekdays,
            prices: p.rates(text)?,
        });
    }
    let mut segments = Vec::with_capacity(s.segment.len());
    for seg in &s.segment {
        segments.push(external_segment(seg, text, basis, application)?);
    }
    let sched = PriceSchedule {
        label: s.label.clone(),
        timezone: s.timezone.clone(),
        periods,
        prices: s.rates(text)?,
        segments,
    };
    // 规则内价格不得为负；SameAsInput 仅限 cache_read；规则分段须满足区间不变量。
    for r in [&sched.prices]
        .into_iter()
        .chain(sched.periods.iter().map(|p| &p.prices))
        .chain(sched.segments.iter().map(|g| &g.prices))
    {
        if let Some((comp, v)) = invalid_rate(r) {
            return Err(format!("时间规则分项 {comp} 价格非法（须为有限非负）: {v}"));
        }
        if let Some(comp) = same_as_input_violation(r) {
            return Err(format!(
                "时间规则分项 {comp} 不支持 same_as_input（当前仅 cache_read 可声明沿用输入价）"
            ));
        }
    }
    validate_segment_rules(&sched.segments)?;
    Ok(sched)
}

/// 外置条目 → PricePlan（Task 4）：四类价可选、分段走统一校验，
/// 任何非法规则拒绝整条并给出诊断（不静默回退到基础价）。
/// Task 4A：时间规则解析失败只跳过该规则（诊断随 Vec 返回），条目其余
/// 部分仍生效。
fn external_model_plan(m: &ExternalModel, text: &str) -> Result<(PricePlan, Vec<String>), String> {
    let basis = parse_external_basis(m.basis.as_deref())?;
    let application = parse_external_application(m.application.as_deref())?;
    let base = m.rates(text)?;
    // 每项非法单价整条拒绝；时间窗口结构非法仍按既有规则仅拒绝该档。
    for schedule in &m.schedule {
        schedule.rates(text)?;
        for p in &schedule.period {
            p.rates(text)?;
        }
        for s in &schedule.segment {
            s.rates(text)?;
        }
    }
    let mut segments = Vec::with_capacity(m.segment.len());
    for s in &m.segment {
        segments.push(external_segment(s, text, basis, application)?);
    }
    let mut rule_warnings = Vec::new();
    let mut schedules = Vec::new();
    for s in &m.schedule {
        match external_schedule_plan(s, text, basis, application) {
            Ok(sched) => schedules.push(sched),
            Err(err) => rule_warnings.push(err),
        }
    }
    // N18：声明了任一分档键才挂分档（缺档 = Unknown，不冒充已知）。
    let plan = PricePlan {
        basis,
        application,
        base,
        segments,
        schedules,
    };
    validate_price_plan(&plan)?;
    Ok((plan, rule_warnings))
}

/// 外置文件不存在时「创建模板」写入的内容。
pub const PRICING_TEMPLATE: &str = r#"# TokenScope 外置价格表（USD / 百万 token）
# 优先级：本文件 > models.dev（主源）> OpenRouter（补充源）。
# 同名模型多渠道并存时，按本次请求的 prompt token 等条件逐候选计价取
# 最高费用（保守估算）。未收录模型按未知价格处理（不猜测）。
# 模型键支持 vendor 写法（匹配取最后一个 / 之后的模型名）；修改保存后
# 下一次统计即生效。
#
# 基础价格（四类字段均可选：缺省 = 沿用/未知；显式 0 = 免费）：

[[model]]
prefix = "claude-opus-5"
input = 5.0
output = 25.0
cache_write = 6.25
cache_read = 0.5

# 上下文分段（可选）：[min_tokens, max_tokens) 左闭右开，末档不写
# max_tokens 表示无上限。分段缺某类价格时沿用基础价。

# [[model.segment]]
# label = ">272K"
# min_tokens = 272001
# input = 8.0
# output = 30.0
# cache_write = 10.0
# cache_read = 0.8
#
# 语义策略（可选）：为价格快照缺 cache_read 的候选显式声明
# 「缓存读按输入价计费」。只改写缺失值，不覆盖已有数字/显式 0；
# channel 省略 = 匹配所有同末段候选；没有候选命中时给出 warning
# （不静默制造价格、不生成新候选）。
#
# [[model_policy]]
# prefix = "gpt-5.4"
# channel = "zenmux"
# cache_read = "same_as_input"
"#;

/// 前缀索引：归一化前缀（字节串，避免多字节切片 panic）→ 同前缀全部条目。
/// 查找时只枚举查询串自身的 ~30 个前缀做哈希命中，复杂度与表大小无关。
type PrefixIndex = std::collections::HashMap<Vec<u8>, Vec<Entry>>;

/// 价格索引快照：三层合并结果的持久化形态（Task 1 起无内置层）。
/// 加载它即可跳过双快照解析与合并（扁平结构，毫秒级）。
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct PricingIndex {
    /// 索引格式版本：B3 起分项可空（v2）；版本不符的旧索引按失效重建。
    #[serde(default = "default_index_v1")]
    pub v: u8,
    /// D2：重建时的诊断（快照缺失/解析失败等）随索引持久化——
    /// 缓存命中也要让用户看见降级状态，不能“命中即无声”。
    #[serde(default)]
    pub warnings: Vec<String>,
    /// 三源签名（路径+大小+mtime），用于判断是否需要重建。
    pub sig: String,
    pub synced_at: String,
    pub entries: Vec<IndexEntry>,
}

fn default_index_v1() -> u8 {
    1
}

/// 索引格式当前版本。
/// Task 2A：v4——匹配键改为末段模型名。v5：单价三态 RateSpec。
/// v6（全计划审核 R01）：OpenRouter 数值缓存价保留——v4/v5 索引可能
/// 携带被错误置 Unknown 的缓存价，**拒绝读取**，一律按来源重建。
/// v7（修复后复核 F04/F05）：恢复入口统一校验——plan 与旧扁平字段先
/// 归一成完整计划再校验；v6 索引可能携带未校验的非法扁平价，**拒绝
/// 读取**，按来源重建。
/// v8（SF03）：签名改为"路径+内容摘要"、读取失败结果不再发布——旧版
/// 索引可能永久记住了无告警的读取失败产物（同 mtime/size 旧签名），
/// **拒绝读取**，按来源重建（候选合法性校验保留）。
/// v9（MP05）：匹配键改为等价键（删除 `-` `.` `_`）——v8 索引里的
/// prefix 是旧规则（`gpt-5.6-sol`），与新查询键（`gpt56sol`）不兼容，
/// **拒绝读取**并按来源离线重建；重建用保留的 `display` 原文重新推导键，
/// 不从压扁后的键反推结构。
/// v10：N18 缓存写分档进入 PricePlan（索引条目随计划序列化）；派生的
/// Anthropic 官方分档也随重建生效——旧索引按 v9 拒读并整份重建。
/// v11（2026-11-13）：T1 OpenRouter 官方渠道分档派生 + T3 线上缺失缓存价
/// 按 0 估算——两处计价规则都改变派生产物与金额，旧 v10 索引**拒绝读取**，
/// 按来源离线重建（升级后无需用户清库/重扫/手改价格文件）。
pub const INDEX_VERSION: u8 = 12;

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct IndexEntry {
    /// 归一化前缀。
    pub prefix: String,
    pub display: String,
    pub name: Option<String>,
    pub tier: u8,
    /// Task 1：分段价格计划（None = 旧索引扁平四价，读取时包装为无分段计划）。
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub plan: Option<PricePlan>,
    pub input: Option<Decimal>,
    pub output: Option<Decimal>,
    pub cache_write: Option<Decimal>,
    pub cache_read: Option<Decimal>,
}

pub fn save_index(path: &Path, index: &PricingIndex) -> anyhow::Result<()> {
    if let Some(dir) = path.parent() {
        std::fs::create_dir_all(dir).with_context(|| format!("创建目录失败: {}", dir.display()))?;
    }
    let json = serde_json::to_string_pretty(index)?;
    crate::fsutil::atomic_write(path, json.as_bytes())
        .with_context(|| format!("写价格索引失败: {}", path.display()))?;
    Ok(())
}

pub fn load_index(path: &Path) -> anyhow::Result<Option<PricingIndex>> {
    if !path.exists() {
        return Ok(None);
    }
    let text = std::fs::read_to_string(path)
        .with_context(|| format!("读价格索引失败: {}", path.display()))?;
    serde_json::from_str(&text)
        .map(Some)
        .with_context(|| format!("价格索引解析失败: {}", path.display()))
}

/// 进程内缓存：签名一致则直接复用，避免每次调用重读快照。
/// Task 2：定价可用性状态（结构化 DTO，前端据此渲染横幅，不解析文本）。
#[derive(Debug, Clone, serde::Serialize)]
#[serde(rename_all = "camelCase")]
pub struct PricingStatus {
    /// SF10：存在可解析费率路径的候选数 > 0（原始条目数不再当可用性）。
    pub modelsdev_available: bool,
    /// 原始条目数（技术诊断：与有效候选数区分"已读取"与"有效可用"）。
    pub modelsdev_count: usize,
    /// SF10：主源有效候选数（校验通过且费率路径可解析）。
    pub modelsdev_valid_count: usize,
    pub modelsdev_synced_at: Option<String>,
    pub openrouter_available: bool,
    /// SF10：补充源有效候选数。
    pub openrouter_valid_count: usize,
    pub external_count: usize,
    /// SF10：外置源有效候选数。
    pub external_valid_count: usize,
    pub has_any_pricing: bool,
    pub needs_sync: bool,
    pub warnings: Vec<String>,
}

/// SF10：定价可用性状态——与估算/列表消费**同一**有效候选集合
///（load_outcome → 校验/策略 → 入表候选），"可用"= 存在可解析费率
/// 路径的候选（明确 0 也算有价）；原始条目数只作技术诊断字段保留。
/// 索引恢复（load_cached）走同一校验与入表路径，恢复出的集合与状态
/// 一致，不构成校验旁路。
pub fn pricing_status(
    external: Option<&Path>,
    modelsdev_snapshot: Option<&Path>,
    openrouter_snapshot: Option<&Path>,
) -> PricingStatus {
    let outcome = Pricing::load_outcome(external, modelsdev_snapshot, openrouter_snapshot);
    let warnings = outcome.warnings();
    let md_valid = outcome.pricing.modelsdev_resolvable_count();
    let or_valid = outcome.pricing.openrouter_resolvable_count();
    let ext_valid = outcome.pricing.external_resolvable_count();
    let external_count = outcome.pricing.external_count();
    PricingStatus {
        modelsdev_available: md_valid > 0,
        modelsdev_count: outcome.raw_modelsdev_count,
        modelsdev_valid_count: md_valid,
        modelsdev_synced_at: outcome.modelsdev_synced_at,
        openrouter_available: or_valid > 0,
        openrouter_valid_count: or_valid,
        external_count,
        external_valid_count: ext_valid,
        has_any_pricing: md_valid > 0 || or_valid > 0 || ext_valid > 0,
        needs_sync: md_valid == 0,
        warnings,
    }
}

/// 进程内价格缓存条目：签名 → (价格表, 重建时诊断)。
type PriceCacheEntry = (String, std::sync::Arc<Pricing>, Vec<String>);
static PRICE_CACHE: std::sync::Mutex<Option<PriceCacheEntry>> = std::sync::Mutex::new(None);

/// 测试专用锁：集成测试串行化进程内单槽价格缓存的断言窗口。
static PRICE_CACHE_TEST_LOCK: std::sync::Mutex<()> = std::sync::Mutex::new(());

/// 测试专用（#[doc(hidden)]）：返回全局价格缓存串行锁（毒化时恢复）。
#[doc(hidden)]
pub fn price_cache_test_lock() -> &'static std::sync::Mutex<()> {
    &PRICE_CACHE_TEST_LOCK
}

/// 测试专用（#[doc(hidden)]）：清空进程内价格缓存（模拟冷启动）。
#[doc(hidden)]
pub fn clear_price_cache_for_tests() {
    *PRICE_CACHE.lock().unwrap() = None;
}

/// SF03：单个价格来源的一次读取健康状态——「不存在」与「存在但读取失败」
/// 必须可区分：失败要携带原因并阻止本次结果进入缓存。
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum SourceHealth {
    /// 未配置（调用方未提供该来源路径）。
    NotConfigured,
    /// 配置了路径但文件不存在（可选文件，正常状态，无告警）。
    NotFound,
    /// 读取成功；digest = 内容摘要（纳入缓存签名，替代仅 mtime/size）。
    Ok { digest: String },
    /// 文件存在但读取失败（权限/共享占用/非法 UTF-8 等）——可恢复故障，
    /// 本次结果不得写内存缓存或磁盘索引。
    ReadFailed { reason: String },
}

impl SourceHealth {
    fn state_token(&self) -> String {
        match self {
            SourceHealth::NotConfigured => "none".to_string(),
            SourceHealth::NotFound => "missing".to_string(),
            SourceHealth::Ok { digest } => format!("sha:{digest}"),
            SourceHealth::ReadFailed { reason } => format!("failed:{reason}"),
        }
    }
}

/// SF03：一次完整加载的产物——价格表、业务诊断、来源健康与可缓存性。
/// 业务诊断（候选/规则拒绝、快照解析失败）可随缓存持久化；读取失败
///（read_failure_warnings 非空）不可缓存。
#[derive(Debug, Clone)]
pub struct PricingLoadOutcome {
    pub pricing: Pricing,
    /// 业务诊断——可随缓存持久化并在命中时持续可见（D2 契约）。
    pub diagnostics: Vec<String>,
    pub external_health: SourceHealth,
    pub modelsdev_health: SourceHealth,
    pub openrouter_health: SourceHealth,
    /// 任一来源读取失败 → false：本次结果只作降级返回，绝不写缓存。
    pub cacheable: bool,
    /// 缓存签名：路径 + 读取健康（成功为内容摘要）。
    pub sig: String,
    /// SF10：来源**原始**条目数（解析前）——与有效候选数区分的技术诊断。
    pub raw_modelsdev_count: usize,
    pub raw_openrouter_count: usize,
    /// models.dev 快照的 synced_at（status 展示用）。
    pub modelsdev_synced_at: Option<String>,
}

impl PricingLoadOutcome {
    /// 读取失败告警（临时 I/O 故障，与业务诊断分开）：携带路径与原因，
    /// 与「文件不存在」不同分支——失败不能伪装成默认值。
    pub fn read_failure_warnings(&self) -> Vec<String> {
        let mut w = Vec::new();
        for (name, health) in [
            ("外置价格文件", &self.external_health),
            ("models.dev 快照", &self.modelsdev_health),
            ("OpenRouter 快照", &self.openrouter_health),
        ] {
            if let SourceHealth::ReadFailed { reason } = health {
                w.push(format!(
                    "{name}读取失败，该层本次不可用（恢复可读后将自动重新加载；原因: {reason}）"
                ));
            }
        }
        w
    }

    /// 完整告警 = 读取失败告警（在前，可见性优先）+ 业务诊断。
    pub fn warnings(&self) -> Vec<String> {
        let mut w = self.read_failure_warnings();
        w.extend(self.diagnostics.iter().cloned());
        w
    }
}

/// SF10：一组费率是否存在显式数值（Fixed 含显式 0）。
fn rates_have_explicit(r: &PriceRates) -> bool {
    matches!(r.input, RateSpec::Fixed(_))
        || matches!(r.output, RateSpec::Fixed(_))
        || matches!(r.cache_write, RateSpec::Fixed(_))
        || matches!(r.cache_read, RateSpec::Fixed(_))
}

/// SF10：计划是否存在可解析费率路径（基础 → 分段 → 时间规则 → period
/// 任一层显式 Fixed，或 SameAsInput(cache_read) 且同层输入价可解析）。
fn plan_has_resolvable_rate_path(plan: &PricePlan) -> bool {
    if rates_have_explicit(&plan.base) {
        return true;
    }
    if matches!(plan.base.cache_read.clone(), RateSpec::SameAsInput)
        && !matches!(plan.base.input.clone(), RateSpec::Unknown)
    {
        return true;
    }
    if plan
        .segments
        .iter()
        .any(|sg| rates_have_explicit(&sg.prices))
    {
        return true;
    }
    for sched in &plan.schedules {
        if rates_have_explicit(&sched.prices) {
            return true;
        }
        if sched.periods.iter().any(|p| rates_have_explicit(&p.prices)) {
            return true;
        }
    }
    false
}

/// 稳定内容摘要（DefaultHasher 固定键，跨进程可复现）——签名纳入内容，
/// 同 mtime/size 的读取失败恢复（同内容）不必等元数据变化。
fn content_digest(bytes: &[u8]) -> String {
    use std::hash::{Hash, Hasher};
    let mut h = std::collections::hash_map::DefaultHasher::new();
    bytes.hash(&mut h);
    format!("{:016x}", h.finish())
}

/// 单来源读取结果：健康分类 + 已验证 UTF-8 的文本（成功时）。
struct SourceFile {
    path: Option<PathBuf>,
    health: SourceHealth,
    text: Option<String>,
}

struct SourceReads {
    external: SourceFile,
    modelsdev: SourceFile,
    openrouter: SourceFile,
}

impl SourceReads {
    fn any_read_failed(&self) -> bool {
        [
            &self.external.health,
            &self.modelsdev.health,
            &self.openrouter.health,
        ]
        .iter()
        .any(|h| matches!(h, SourceHealth::ReadFailed { .. }))
    }

    fn sig(&self) -> String {
        // MP05：签名同时携带**匹配规则版本**——规则升级（等价键、边界回退）
        // 时即使来源字节一模一样，也必须重建候选索引并让前端快照的价格修订
        // 变化（否则旧规则算出的金额会被当成同一修订继续复用）。
        let mut parts = vec![format!("rules:{INDEX_VERSION}")];
        parts.extend(
            [&self.external, &self.modelsdev, &self.openrouter]
                .iter()
                .map(|f| {
                    let p = f
                        .path
                        .as_deref()
                        .map(|p| p.display().to_string())
                        .unwrap_or_else(|| "-".to_string());
                    format!("{p}:{}", f.health.state_token())
                }),
        );
        parts.join("|")
    }
}

/// 统一来源读取：reader 可注入（测试复现 PermissionDenied/共享占用等）。
/// NotFound 与其他 io 错误分属不同分支；非法 UTF-8 也是读取失败。
/// 成功时内容只读一次，摘要与解析共用同一份字节（避免 TOCTOU）。
fn read_source(
    path: Option<&Path>,
    reader: &dyn Fn(&Path) -> std::io::Result<Vec<u8>>,
) -> SourceFile {
    let Some(path) = path else {
        return SourceFile {
            path: None,
            health: SourceHealth::NotConfigured,
            text: None,
        };
    };
    match reader(path) {
        Ok(bytes) => match String::from_utf8(bytes) {
            Ok(text) => SourceFile {
                path: Some(path.to_path_buf()),
                health: SourceHealth::Ok {
                    digest: content_digest(text.as_bytes()),
                },
                text: Some(text),
            },
            Err(_) => SourceFile {
                path: Some(path.to_path_buf()),
                health: SourceHealth::ReadFailed {
                    reason: format!("{}（内容不是合法 UTF-8）", path.display()),
                },
                text: None,
            },
        },
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => SourceFile {
            path: Some(path.to_path_buf()),
            health: SourceHealth::NotFound,
            text: None,
        },
        Err(e) => SourceFile {
            path: Some(path.to_path_buf()),
            health: SourceHealth::ReadFailed {
                reason: format!("{}（{}: {e}）", path.display(), e.kind()),
            },
            text: None,
        },
    }
}

fn read_sources(
    external: Option<&Path>,
    modelsdev_snapshot: Option<&Path>,
    openrouter_snapshot: Option<&Path>,
    reader: &dyn Fn(&Path) -> std::io::Result<Vec<u8>>,
) -> SourceReads {
    SourceReads {
        external: read_source(external, reader),
        modelsdev: read_source(modelsdev_snapshot, reader),
        openrouter: read_source(openrouter_snapshot, reader),
    }
}

#[derive(Debug, Clone)]
pub struct Pricing {
    by_prefix: PrefixIndex,
    model_stats: model_stats::ModelStatsGrouping,
    /// 展示名独立目录：不随报价索引恢复，冻结自来源快照或内嵌公开规范名。
    display_names: model_display::NameCatalog,
}

impl Default for Pricing {
    /// Task 1：默认空表——没有显式来源时不会偷偷给价（不变量 1）。
    fn default() -> Self {
        Self::empty()
    }
}

impl Pricing {
    /// 空价格表（无任何来源时的起点）。
    pub fn empty() -> Self {
        Self {
            by_prefix: PrefixIndex::new(),
            model_stats: model_stats::ModelStatsGrouping::default(),
            display_names: model_display::NameCatalog::offline(),
        }
    }

    /// 测试用：使用合成的随包展示名目录 JSON 验证离线与快照解析。
    pub fn with_display_catalog_json_for_tests(mut self, json: &str) -> Self {
        self.display_names = self.display_names.with_embedded_json_for_tests(json);
        self
    }

    fn add_entry(&mut self, e: Entry) {
        self.by_prefix
            .entry(e.prefix.as_bytes().to_vec())
            .or_default()
            .push(e);
    }

    /// RC05：保守估算本价格表被保留时的堆占用（字节）。
    ///
    /// 覆盖：`HashMap` 桶数组与每桶开销、键 `Vec<u8>` 容量、每个条目的
    /// `prefix`/`display`/`name` 字符串、价格计划的上下文分段与峰谷时间
    /// 规则（含 `label`/`timezone`/`weekdays` 字符串与规则内嵌套分段）。
    /// `PriceRates`/`RateSpec` 无堆分配，已含在 `size_of::<Entry>()` 内。
    ///
    /// 共享同一价格表的多个查询会话按**重复记账**处理（保守上界）。
    pub fn retained_bytes(&self) -> Result<usize, String> {
        use crate::report::retained::{
            ByteCount, MAP_BUCKET_OVERHEAD, capacity_bytes, opt_string_bytes, string_bytes,
            vec_bytes,
        };
        let mut n = ByteCount::default();
        // 桶数组本身：容量 ×（桶元素 + 每桶开销）+ 分配开销，受检乘法。
        n.add(capacity_bytes(
            self.by_prefix.capacity(),
            std::mem::size_of::<(Vec<u8>, Vec<Entry>)>() + MAP_BUCKET_OVERHEAD,
        )?)?;
        for (key, entries) in &self.by_prefix {
            n.add(vec_bytes(key)?)?;
            n.add(vec_bytes(entries)?)?;
            for e in entries {
                n.add(string_bytes(&e.prefix)?)?;
                n.add(string_bytes(&e.display)?)?;
                n.add(opt_string_bytes(&e.name)?)?;
                n.add(plan_bytes(&e.plan)?)?;
            }
        }
        n.add(self.model_stats.retained_bytes()?)?;
        n.add(self.display_names.retained_bytes()?)?;
        Ok(n.get())
    }

    fn all_entries(&self) -> impl Iterator<Item = &Entry> {
        self.by_prefix.values().flatten()
    }

    /// 导出索引快照（同步后/重建后写入，供下次启动快速加载）。
    pub fn to_index(&self, sig: String, synced_at: String, warnings: Vec<String>) -> PricingIndex {
        PricingIndex {
            v: INDEX_VERSION,
            warnings,
            sig,
            synced_at,
            entries: self
                .all_entries()
                .map(|e| IndexEntry {
                    prefix: e.prefix.clone(),
                    display: e.display.clone(),
                    name: e.name.clone(),
                    tier: e.tier,
                    plan: Some(e.plan.clone()),
                    input: e.plan.base.input.resolve_direct(),
                    output: e.plan.base.output.resolve_direct(),
                    cache_write: e.plan.base.cache_write.resolve_direct(),
                    cache_read: e.plan.base.cache_read.resolve_direct(),
                })
                .collect(),
        }
    }

    /// 从索引恢复（扁平结构，跳过双快照解析与合并）。
    pub fn from_index(index: &PricingIndex) -> Self {
        let mut pricing = Self::empty();
        for e in &index.entries {
            // F05：plan 与旧扁平字段统一归一成完整计划后校验——独立恢复
            // 通道同样不留未校验入口。非法条目跳过（load_cached 已在索引
            // 级检测非法并整份按来源重建，此处为直接调用的防御性兜底）。
            let plan = index_entry_plan(e);
            if price_plan_invalid(&plan) {
                log::warn!(
                    "价格索引条目 {} 存在非法单价，已跳过（索引应按来源重建）",
                    e.display
                );
                continue;
            }
            pricing.add_entry(Entry {
                prefix: e.prefix.clone(),
                display: e.display.clone(),
                name: e.name.clone(),
                plan,
                tier: e.tier,
            });
        }
        pricing
    }

    /// 三层合并（Task 1）：openrouter/models.dev 快照叠加在空表上，外置最终覆盖。
    /// 各快照文件缺失 → 静默跳过该层；解析失败 → 警告并跳过该层。
    /// （SF03：读取失败与缺失分属不同状态，见 [`Self::load_outcome`]。）
    pub fn load(
        external: Option<&Path>,
        modelsdev_snapshot: Option<&Path>,
        openrouter_snapshot: Option<&Path>,
    ) -> (Self, Vec<String>) {
        let outcome = Self::load_outcome(external, modelsdev_snapshot, openrouter_snapshot);
        let warnings = outcome.warnings();
        (outcome.pricing, warnings)
    }

    /// SF03：完整加载产物（生产读取路径）。
    pub fn load_outcome(
        external: Option<&Path>,
        modelsdev_snapshot: Option<&Path>,
        openrouter_snapshot: Option<&Path>,
    ) -> PricingLoadOutcome {
        Self::load_outcome_with(external, modelsdev_snapshot, openrouter_snapshot, &|p| {
            std::fs::read(p)
        })
    }

    /// SF03：同 [`Self::load_outcome`]，但来源读取可注入——测试用注入
    /// reader 复现 PermissionDenied/共享占用等确定性故障（不用 sleep 猜）。
    pub fn load_outcome_with(
        external: Option<&Path>,
        modelsdev_snapshot: Option<&Path>,
        openrouter_snapshot: Option<&Path>,
        reader: &dyn Fn(&Path) -> std::io::Result<Vec<u8>>,
    ) -> PricingLoadOutcome {
        let reads = read_sources(external, modelsdev_snapshot, openrouter_snapshot, reader);
        Self::build_from_reads(reads)
    }

    fn availability_for(file: &SourceFile) -> model_display::SnapshotAvailability {
        match file.health {
            SourceHealth::Ok { .. } => model_display::SnapshotAvailability::Available,
            SourceHealth::NotConfigured | SourceHealth::NotFound => {
                model_display::SnapshotAvailability::NotSynced
            }
            SourceHealth::ReadFailed { .. } => model_display::SnapshotAvailability::LoadFailed,
        }
    }

    /// 从已读取的来源文本构建价格表（读取失败层跳过，由 health/告警表达）。
    fn build_from_reads(reads: SourceReads) -> PricingLoadOutcome {
        let cacheable = !reads.any_read_failed();
        let sig = reads.sig();
        let mut pricing = Self::empty();
        let mut diagnostics = Vec::new();
        let mut raw_modelsdev_count = 0usize;
        let mut raw_openrouter_count = 0usize;
        let mut modelsdev_synced_at = None;
        let mut modelsdev_avail = Self::availability_for(&reads.modelsdev);
        let mut openrouter_avail = Self::availability_for(&reads.openrouter);
        let mut modelsdev_snap: Option<crate::modelsdev::Snapshot> = None;
        let mut openrouter_snap: Option<openrouter::Snapshot> = None;

        if let Some(text) = reads.modelsdev.text.as_deref() {
            match crate::modelsdev::parse_snapshot_text(text) {
                Ok(snapshot) => {
                    pricing.model_stats = model_stats::ModelStatsGrouping::from_snapshot(&snapshot);
                    raw_modelsdev_count = snapshot.entries.len();
                    modelsdev_synced_at = Some(snapshot.synced_at.clone());
                    for e in &snapshot.entries {
                        // Task 2：快照分段（models.dev size 语义已在同步时
                        // 转换为规范 [min, max)）→ PriceSegment。非法规则
                        // 防御性丢弃分段只留基础价，并给出诊断。
                        let md_provider = e.id.split_once('/').map(|(p, _)| p.to_string());
                        let segments = e
                            .segments
                            .iter()
                            .map(|s| PriceSegment {
                                label: s.label.clone(),
                                min_tokens: s.min_tokens,
                                max_tokens: s.max_tokens,
                                prices: PriceRates {
                                    // N18：分段级分档（显式优先，否则官方
                                    // 渠道按该段自身数据自证派生）。
                                    cache_write_tiers: md_provider
                                        .as_deref()
                                        .and_then(|p| modelsdev_segment_cache_write_tiers(p, s)),
                                    ..PriceRates::from_options(
                                        s.input.clone(),
                                        s.output.clone(),
                                        s.cache_write.clone(),
                                        s.cache_read.clone(),
                                    )
                                },
                            })
                            .collect::<Vec<_>>();
                        let base = PriceRates {
                            // N18：Anthropic 官方渠道按发布价自证派生 1h 档；
                            // 其他渠道/无依据一律 None（分档价未知）。
                            cache_write_tiers: modelsdev_cache_write_tiers(e),
                            ..PriceRates::from_options(
                                e.input.clone(),
                                e.output.clone(),
                                e.cache_write.clone(),
                                e.cache_read.clone(),
                            )
                        };
                        let plan = PricePlan {
                            basis: Some(PricingBasis::PromptTokens),
                            application: Some(PricingApplication::WholeRequest),
                            base: base.clone(),
                            segments: segments.clone(),
                            schedules: Vec::new(),
                        };
                        // R06：显式数值非法（NaN/inf/负）→ 拒绝整条候选，
                        // 不得借"降级保留基础价"恢复非法值；分段**结构**错误
                        // 在数值合法的前提下才降级为仅基础价（既有契约）。
                        // N18：基础层与分段层的显式缓存写分档价同规则。
                        if invalid_rate(&plan.base).is_some()
                            || rates_tiers_invalid(&plan.base)
                            || plan.segments.iter().any(|sg| {
                                invalid_rate(&sg.prices).is_some()
                                    || rates_tiers_invalid(&sg.prices)
                            })
                        {
                            diagnostics.push(format!(
                                "models.dev 条目 {} 存在非法单价（含缓存写分档价；须为有限非负），该条目已拒绝",
                                e.id
                            ));
                            continue;
                        }
                        let plan = match validate_price_plan(&plan) {
                            Ok(()) => plan,
                            Err(err) => {
                                diagnostics.push(format!(
                                    "models.dev 条目 {} 分段规则非法（{err}），仅保留基础价",
                                    e.id
                                ));
                                PricePlan {
                                    basis: Some(PricingBasis::PromptTokens),
                                    application: Some(PricingApplication::WholeRequest),
                                    base,
                                    segments: Vec::new(),
                                    schedules: Vec::new(),
                                }
                            }
                        };
                        if empty_model_key(&e.id) {
                            diagnostics.push(format!(
                                "models.dev 条目 {} 的模型标识归一后为空，已拒绝",
                                e.id
                            ));
                            continue;
                        }
                        pricing.add_entry(Entry {
                            prefix: match_key(&e.id),
                            display: e.id.clone(),
                            name: e.name.clone(),
                            plan,
                            tier: TIER_MODELSDEV,
                        });
                    }
                    modelsdev_snap = Some(snapshot);
                }
                Err(e) => {
                    modelsdev_avail = model_display::SnapshotAvailability::LoadFailed;
                    let path = reads
                        .modelsdev
                        .path
                        .as_deref()
                        .map(|p| p.display().to_string())
                        .unwrap_or_default();
                    diagnostics.push(format!(
                        "models.dev 快照解析失败，该层已忽略: {path}（{e:#}）"
                    ));
                }
            }
        }

        if let Some(text) = reads.openrouter.text.as_deref() {
            match openrouter::parse_snapshot_text(text) {
                Ok(snapshot) => {
                    raw_openrouter_count = snapshot.entries.len();
                    for e in &snapshot.entries {
                        // Task 3：OpenRouter overrides（USD/token，inclusive
                        // 下界：prompt >= min 即命中）→ 规范分段 [min,
                        // next_min) 并 ×1e6 统一为 USD/百万 token；基础价
                        // 覆盖最低阈值以下。基础价维持 prompt/completion
                        // 两价口径（缓存分项按未知，R05 → C5）。
                        let segments = e
                            .overrides
                            .iter()
                            .enumerate()
                            .map(|(i, o)| {
                                let conv = |v: Option<Decimal>| {
                                    RateSpec::fixed_or_unknown(per_million(&v))
                                };
                                PriceSegment {
                                    label: Some(format!("≥{}", o.min_prompt_tokens)),
                                    min_tokens: o.min_prompt_tokens,
                                    max_tokens: e.overrides.get(i + 1).map(|n| n.min_prompt_tokens),
                                    prices: PriceRates {
                                        input: conv(o.prompt.clone()),
                                        output: conv(o.completion.clone()),
                                        cache_write: conv(o.cache_write.clone()),
                                        cache_read: conv(o.cache_read.clone()),
                                        cache_write_tiers: None,
                                    },
                                }
                            })
                            .collect::<Vec<_>>();
                        let or_plan = PricePlan {
                            basis: Some(PricingBasis::PromptTokens),
                            application: Some(PricingApplication::WholeRequest),
                            // R01：快照中的数值缓存价保留（×1e6 统一
                            // USD/M），缺失保持 Unknown，显式 0 = 免费。
                            base: PriceRates {
                                input: RateSpec::fixed_or_unknown(per_million(&e.prompt)),
                                output: RateSpec::fixed_or_unknown(per_million(&e.completion)),
                                cache_write: RateSpec::fixed_or_unknown(per_million(
                                    &e.cache_write,
                                )),
                                cache_read: RateSpec::fixed_or_unknown(per_million(&e.cache_read)),
                                // T1（2026-11-13）：官方渠道发布价自证派生
                                // 5m/1h 分档（与 models.dev Anthropic 同规
                                // 则）；其他渠道/自证不过 → None。
                                cache_write_tiers: openrouter_cache_write_tiers(e),
                            },
                            segments,
                            schedules: Vec::new(),
                        };
                        // R06：显式数值非法（含换算后非有限）→ 拒绝整条
                        if invalid_rate(&or_plan.base).is_some()
                            || or_plan
                                .segments
                                .iter()
                                .any(|sg| invalid_rate(&sg.prices).is_some())
                        {
                            diagnostics.push(format!(
                                "OpenRouter 条目 {} 存在非法单价（须为有限非负），该条目已拒绝",
                                e.id
                            ));
                            continue;
                        }
                        if empty_model_key(&e.id) {
                            diagnostics.push(format!(
                                "OpenRouter 条目 {} 的模型标识归一后为空，已拒绝",
                                e.id
                            ));
                            continue;
                        }
                        pricing.add_entry(Entry {
                            prefix: match_key(&e.id),
                            display: e.id.clone(),
                            name: e.name.clone(),
                            plan: or_plan,
                            tier: TIER_OPENROUTER,
                        });
                    }
                    openrouter_snap = Some(snapshot);
                }
                Err(e) => {
                    openrouter_avail = model_display::SnapshotAvailability::LoadFailed;
                    let path = reads
                        .openrouter
                        .path
                        .as_deref()
                        .map(|p| p.display().to_string())
                        .unwrap_or_default();
                    diagnostics.push(format!(
                        "OpenRouter 快照解析失败，该层已忽略: {path}（{e:#}）"
                    ));
                }
            }
        }

        pricing.display_names = model_display::NameCatalog::from_snapshots(
            modelsdev_snap.as_ref(),
            modelsdev_avail,
            openrouter_snap.as_ref(),
            openrouter_avail,
        );

        if let (Some(path), Some(text)) = (
            reads.external.path.as_deref(),
            reads.external.text.as_deref(),
        ) {
            let parsed: ExternalFile = match toml::from_str(text) {
                Ok(p) => p,
                Err(e) => {
                    diagnostics.push(format!(
                        "外置价格文件解析失败，该层已忽略: {}（{e}）",
                        path.display()
                    ));
                    return PricingLoadOutcome {
                        pricing,
                        diagnostics,
                        external_health: reads.external.health.clone(),
                        modelsdev_health: reads.modelsdev.health.clone(),
                        openrouter_health: reads.openrouter.health.clone(),
                        cacheable,
                        sig,
                        raw_modelsdev_count,
                        raw_openrouter_count,
                        modelsdev_synced_at,
                    };
                }
            };
            for m in parsed.model {
                let display = m.prefix.clone();
                if empty_model_key(&display) {
                    diagnostics.push(format!("外置条目 {display} 的模型标识归一后为空，已忽略"));
                    continue;
                }
                match external_model_plan(&m, text) {
                    Ok((plan, rule_warnings)) => {
                        for w in rule_warnings {
                            diagnostics.push(format!("外置条目 {display}: {w}"));
                        }
                        pricing.add_entry(Entry {
                            prefix: match_key(&m.prefix),
                            display,
                            name: None,
                            plan,
                            tier: TIER_EXTERNAL,
                        });
                    }
                    Err(err) => diagnostics.push(format!("外置条目 {display} 已忽略: {err}")),
                }
            }
            pricing.apply_model_policies(&parsed.model_policy, &mut diagnostics);
        }

        PricingLoadOutcome {
            pricing,
            diagnostics,
            external_health: reads.external.health.clone(),
            modelsdev_health: reads.modelsdev.health.clone(),
            openrouter_health: reads.openrouter.health.clone(),
            cacheable,
            sig,
            raw_modelsdev_count,
            raw_openrouter_count,
            modelsdev_synced_at,
        }
    }

    /// 应用 [[model_policy]]（Task 3）：只把匹配候选的 Unknown cache_read
    /// 改写为声明值；已有明确数字/显式 0 不覆盖；无命中给出 warning，
    /// 不静默制造价格、不生成新候选。
    fn apply_model_policies(
        &mut self,
        policies: &[ExternalModelPolicy],
        warnings: &mut Vec<String>,
    ) {
        for pol in policies {
            let spec = match pol.cache_read.as_deref() {
                Some("same_as_input") => RateSpec::SameAsInput,
                Some(other) => {
                    warnings.push(format!(
                        "外置 model_policy {:?}: 不支持的 cache_read 值 {other:?}（仅支持 \"same_as_input\"），策略已忽略",
                        pol.prefix
                    ));
                    continue;
                }
                None => {
                    warnings.push(format!(
                        "外置 model_policy {:?}: 未声明 cache_read，策略已忽略",
                        pol.prefix
                    ));
                    continue;
                }
            };
            let key = match_key(&pol.prefix);
            let mut hits = 0usize;
            let mut skipped_explicit = 0usize;
            if let Some(group) = self.by_prefix.get_mut(key.as_bytes()) {
                for e in group {
                    if let Some(ch) = &pol.channel
                        && e.display.split_once('/').map(|(c, _)| c) != Some(ch.as_str())
                    {
                        continue;
                    }
                    if let Some(src) = &pol.source
                        && tier_name(e.tier) != src.as_str()
                    {
                        continue;
                    }
                    hits += 1;
                    if e.plan.base.cache_read == RateSpec::Unknown {
                        e.plan.base.cache_read = spec.clone();
                        log::info!("model_policy 生效：{} cache_read 沿用输入价", e.display);
                    } else {
                        skipped_explicit += 1;
                    }
                }
            }
            if hits == 0 {
                warnings.push(format!(
                    "外置 model_policy {:?}: 没有命中任何候选（模型未收录或 channel/source 限定过严），未生成价格",
                    pol.prefix
                ));
            } else if skipped_explicit > 0 {
                log::debug!(
                    "model_policy {:?}: {skipped_explicit} 个候选已有明确 cache_read，未被覆盖",
                    pol.prefix
                );
            }
        }
    }

    /// 层级优先（外置 > models.dev > OpenRouter），并列时完整匹配优先、
    /// 前缀更长优先、原始键字典序（Task 2A tie-break，不含请求条件）。
    /// **计费入口是 `estimate`**：它按本次请求条件对候选逐一并取最高费用；
    /// `lookup` 仅用于无请求上下文的快速判定（测试/预热）。
    ///
    /// 热路径（每事件一次 × 数千条目）：匹配键在加载时已归一化为末段，
    /// 这里零分配枚举查询末段自身的前缀（≤30 个）做哈希命中。
    pub fn lookup(&self, model: &str) -> Option<ModelPrice> {
        let cands = self.collect_candidates(model);
        let best =
            cands
                .into_iter()
                .fold(None::<(&Entry, MatchMode)>, |acc, (e, m)| match acc {
                    Some((be, bm)) if tie_rank(be, bm) >= tie_rank(e, m) => Some((be, bm)),
                    _ => Some((e, m)),
                })?;
        Some(ModelPrice {
            plan: best.0.plan.clone(),
        })
    }

    /// 候选收集（Task 2A + MP01，分阶段回退，阶段内不混匹配方式）：
    /// 1) 完整匹配（含 variant，等价键完全一致）；
    /// 2) 完整匹配 variant 回退（查询带 variant 但条目只有基名）；
    /// 3) 边界前缀匹配（条目 variant 必须与查询一致）；
    /// 4) 边界前缀 + variant 回退。
    ///
    /// MP01：前缀只能在查询基名的**分隔符边界**（等价键偏移）处截断——
    /// `opus55-20261010` 可回退到 `opus55`；`opus550` 不含边界，不得命中
    /// `opus55`，`gpt-50` 也不得命中 `gpt5`（边界偏移 3 → 只允许 `gpt`）。
    /// 免费（`:free`）等变体条目只在查询 variant 完全一致时命中，基名价格
    /// 对变体查询的套用仅发生在显式标记的回退段。
    fn collect_candidates(&self, model: &str) -> Vec<(&Entry, MatchMode)> {
        let id = crate::model_identity::ModelIdentity::parse(model);
        if id.is_empty_key() {
            // 压缩后为空的基名不是通配价格：按未收录处理。
            return Vec::new();
        }
        let leaf = id.leaf_key().to_string();
        let variant_key = id.variant_key();
        let mut cands: Vec<(&Entry, MatchMode)> = Vec::new();

        // 1) 完整匹配（等价键，含 variant）。
        if let Some(group) = self.by_prefix.get(leaf.as_bytes()) {
            cands.extend(group.iter().map(|e| (e, MatchMode::Full)));
        }
        if !cands.is_empty() {
            return cands;
        }
        // 2) 完整匹配 variant 回退（查询带 variant、条目只有基名）。
        if variant_key.is_some()
            && let Some(group) = self.by_prefix.get(id.base_key().as_bytes())
        {
            cands.extend(group.iter().map(|e| (e, MatchMode::FullVariantFallback)));
        }
        if !cands.is_empty() {
            return cands;
        }
        // 3) 边界前缀匹配（变体一致；变体携带的条目只会精确命中）。
        for &k in id.boundaries().iter().rev() {
            let prefix = id.base_prefix(k);
            let key = match &variant_key {
                Some(v) => format!("{prefix}:{v}"),
                None => prefix,
            };
            if let Some(group) = self.by_prefix.get(key.as_bytes()) {
                cands.extend(group.iter().map(|e| (e, MatchMode::Prefix)));
            }
        }
        if !cands.is_empty() {
            return cands;
        }
        // 4) 边界前缀 + variant 回退（条目必须无 variant）。
        if variant_key.is_some() {
            for &k in id.boundaries().iter().rev() {
                let prefix = id.base_prefix(k);
                if let Some(group) = self.by_prefix.get(prefix.as_bytes()) {
                    cands.extend(
                        group
                            .iter()
                            .filter(|e| !e.prefix.contains(':'))
                            .map(|e| (e, MatchMode::PrefixVariantFallback)),
                    );
                }
            }
        }
        cands
    }

    /// 返回 None 表示模型未收录（unknown），不是 0 费用。
    /// 分项计价（B3）：已知分项计价求和；未知分项（None）的 token 进
    /// unknown 且 complete=false——缺价格 ≠ 0 价格。
    /// Task 2A：先按末段键收集候选，再对每个候选用**本次请求条件**
    /// （basis token、分段规则与事件时间）计算总费用，取最高者作为保守
    /// 估算；并列按来源优先级 > 完整匹配 > 前缀更长 > 原始键打破。
    /// 禁止跨候选拼价：四类单价全部来自最终选中的同一个候选。
    /// Task 4A：`at` 是**历史事件时间**（调用方必须传事件 timestamp，
    /// 不得用当前墙上时钟替代）；候选的峰谷规则按它换算命中档，
    /// 同候选多条规则命中时各自计价取最高。
    /// 只有 Antigravity CLI 的占位 ID 表示缺失模型，不能当作真实费率键。
    pub fn estimate_for_agent(
        &self,
        agent: AgentKind,
        model: &str,
        tokens: &TokenCounts,
        ts: jiff::Timestamp,
    ) -> Option<CostEstimate> {
        if agent.is_unknown_model(model) {
            return None;
        }
        self.estimate(model, tokens, ts)
    }

    pub fn estimate(
        &self,
        model: &str,
        t: &TokenCounts,
        at: jiff::Timestamp,
    ) -> Option<CostEstimate> {
        let cands = self.collect_candidates(model);
        if cands.is_empty() {
            return None;
        }
        // Task 1（分段计价）：basis = prompt token（input + cache_write +
        // cache_read），整笔请求切换档位；输出不参与档位选择（不变量 2）。
        let basis_value = t.prompt_tokens();
        let cand_count = cands.len();
        // 两阶段选择（缓存读取定价解析计划 Task 4）：先按请求条件对每个
        // 候选计价，拆分完整/不完整两组；在**完整候选**中取最高费用——
        // 缺价分项不得按 0 与完整候选比较（那会把可避免的 unknown 伪装成
        // 更便宜）；没有完整候选才回退到部分候选中已知费用最高者。
        // 同价 tie-break 不变：来源优先级 > 完整匹配 > 前缀长度 > 原始键。
        // 禁止跨候选拼价：最终公式仍来自同一个候选。
        type Cand<'a> = (
            CostEstimate,
            MatchMode,
            &'a Entry,
            Option<&'a PriceSchedule>,
            usize,
        );
        let mut complete_set: Vec<Cand> = Vec::new();
        let mut partial_set: Vec<Cand> = Vec::new();
        for (e, mode) in cands {
            // R02：候选内择优与外层同规则——当前时刻**适用的时间规则**为
            // 竞争集合（规则命中时基础价仅供缺字段继承，不作为常驻竞争
            // 者，否则谷价永远被基础价压住）；无适用规则才用默认计划。
            // F02：未命中且无显式声明的空规则整体跳过，不重引基础价。
            // 规则之间：完整优先 → 费用降序 → 声明顺序（稳定）。
            let rules = matching_time_rules(&e.plan, at, basis_value);
            let (est, sched, excluded) = if rules.is_empty() {
                (estimate_entry(e, basis_value, t, None), None, 0)
            } else {
                // 每条适用规则各自计价；inner 选择 = 完整优先 → 费用降序
                // → 声明顺序（稳定）。胜出规则完整时，其余不完整规则计入
                // 排除诊断（它们的已知小计可能虚高，不参与主估算）。
                let mut best: Option<(CostEstimate, &PriceSchedule)> = None;
                for (sched, period) in &rules {
                    let est = estimate_entry(e, basis_value, t, Some((sched, *period)));
                    best = match &best {
                        None => Some((est, sched)),
                        Some((b, _)) => {
                            if (est.complete && !b.complete)
                                || (est.complete == b.complete && est.cost > b.cost)
                            {
                                Some((est, sched))
                            } else {
                                best
                            }
                        }
                    };
                }
                let (best_est, best_sched) = best.unwrap();
                // 胜出规则完整时，同候选内不完整规则全部计为被排除；
                // 胜出规则本身不完整（无完整规则）时无"排除"可言。
                let excluded = if best_est.complete {
                    rules
                        .iter()
                        .filter(|(s, p)| !estimate_entry(e, basis_value, t, Some((s, *p))).complete)
                        .count()
                } else {
                    0
                };
                (best_est, Some(best_sched), excluded)
            };
            if est.complete {
                complete_set.push((est, mode, e, sched, excluded));
            } else {
                partial_set.push((est, mode, e, sched, excluded));
            }
        }
        let (pool, reason) = if !complete_set.is_empty() {
            (&complete_set, "highest_complete_cost")
        } else {
            (&partial_set, "highest_partial_cost")
        };
        let excluded = if reason == "highest_complete_cost" {
            partial_set.len()
        } else {
            0
        };
        let mut best: Option<&Cand> = None;
        for cand in pool.iter() {
            best = match best {
                Some((b, bm, be, _, _)) => {
                    if cand.0.cost > b.cost
                        || (cand.0.cost == b.cost && tie_rank(cand.2, cand.1) > tie_rank(be, *bm))
                    {
                        Some(cand)
                    } else {
                        best
                    }
                }
                None => Some(cand),
            };
        }
        let (mut est, mode, e, sched, winner_excluded) = best.expect("候选非空时池必非空").clone();
        // R02：规则级诊断只统计**胜出候选内部**被排除的不完整时间规则
        //（其他候选的规则排除与本次公式无关，不冒充渠道计数）。
        // 结构化提示：完整候选胜出但有不完整候选被排除——结果不是所有
        // 渠道的严格上界（不完整候选若补价可能更高）。
        //
        // N18：被排除的原因必须如实区分——「事件缺少 5m/1h 分项」不是
        // 「候选缺少价格」。前者是输入数据（事件）缺分档，后者是价格源
        // 缺价；文案不得互换。
        let excluded_candidate_warning = if excluded > 0 {
            let names = partial_set
                .iter()
                .map(|(_, _, pe, _, _)| pe.display.as_str())
                .collect::<Vec<_>>()
                .join("、");
            let split_excluded = partial_set
                .iter()
                .filter(|(pe, _, _, _, _)| pe.cache_write_split_estimated)
                .count();
            let price_excluded = excluded.saturating_sub(split_excluded);
            if split_excluded > 0 && price_excluded == 0 {
                Some(format!(
                    "有 {split_excluded} 个候选提供写入分档价，但事件缺少 5 分钟/1 小时写入分项，未参与主估算（{names}）；实际写费可能更高"
                ))
            } else if split_excluded > 0 {
                Some(format!(
                    "有 {excluded} 个候选未参与主估算（{names}）：{split_excluded} 个因事件缺少 5 分钟/1 小时写入分项、{price_excluded} 个因缺少价格；实际最高费用可能更高"
                ))
            } else {
                Some(format!(
                    "有 {excluded} 个候选因缺少价格未参与主估算（{names}）；若其缺失分项有价，实际最高费用可能更高"
                ))
            }
        } else {
            None
        };
        est.matched = Some(MatchedCandidate {
            raw_key: e.display.clone(),
            channel: e.display.split_once('/').map(|(c, _)| c.to_string()),
            source: tier_name(e.tier).to_string(),
            matched_key: e.prefix.clone(),
            match_mode: mode,
            candidate_count: cand_count,
            reason: reason.to_string(),
            schedule_label: sched.and_then(|s| s.label.clone()),
            schedule_timezone: sched.and_then(|s| s.timezone.clone()),
            request_at: Some(at.to_string()),
            complete_candidate_count: complete_set.len(),
            incomplete_candidate_count: partial_set.len(),
            incomplete_candidates_excluded: excluded,
        });
        est.excluded_incomplete_schedules = winner_excluded;
        est.excluded_candidate_warning = excluded_candidate_warning;
        Some(est)
    }
}

impl Pricing {
    /// GUI 设置页条目（合并视图，含来源、显示名与同前缀 OpenRouter 对照价）。
    pub fn entries(&self) -> Vec<PricingEntry> {
        // OpenRouter 层按等价前缀索引，供非 OpenRouter 行对照（精确同前缀）。
        // MP02：等价化后同前缀可能有多条（不同渠道）——HashMap 的"后写覆盖"
        // 会随条目顺序变化，这里改为按 (display, name) 稳定序择一，保证视图与
        // 加载顺序无关；对照价仍取自**一条完整记录**，不拼接分项。
        let mut or_by_prefix: std::collections::HashMap<&str, &Entry> =
            std::collections::HashMap::new();
        for e in self.all_entries().filter(|e| e.tier == TIER_OPENROUTER) {
            match or_by_prefix.entry(e.prefix.as_str()) {
                std::collections::hash_map::Entry::Occupied(mut slot) => {
                    if entry_display_order(e, slot.get()) {
                        slot.insert(e);
                    }
                }
                std::collections::hash_map::Entry::Vacant(v) => {
                    v.insert(e);
                }
            }
        }
        self.all_entries()
            .map(|e| {
                let openrouter = or_by_prefix
                    .get(e.prefix.as_str())
                    .map(|o| OpenRouterPrice {
                        input: o.plan.base.input.clone(),
                        output: o.plan.base.output.clone(),
                        cache_write: o.plan.base.cache_write.clone(),
                        cache_read: o.plan.base.cache_read.clone(),
                        name: o.name.clone(),
                    });
                // SF07：SameAsInput 的基础输入价 Unknown → 依赖未定也算
                // 基础不完整（提示"沿用输入价但输入价未知"）。
                let input_dependent_undefined = e.plan.base.cache_read == RateSpec::SameAsInput
                    && e.plan.base.input == RateSpec::Unknown;
                PricingEntry {
                    prefix: e.display.clone(),
                    name: e.name.clone(),
                    channel: e.display.split_once('/').map(|(c, _)| c.to_string()),
                    input: e.plan.base.input.clone(),
                    output: e.plan.base.output.clone(),
                    cache_write: e.plan.base.cache_write.clone(),
                    cache_read: e.plan.base.cache_read.clone(),
                    base_incomplete: input_dependent_undefined
                        || e.plan.base.input == RateSpec::Unknown
                        || e.plan.base.output == RateSpec::Unknown
                        || e.plan.base.cache_write == RateSpec::Unknown
                        || e.plan.base.cache_read == RateSpec::Unknown,
                    source: match e.tier {
                        TIER_EXTERNAL => "外置",
                        TIER_MODELSDEV => "models.dev",
                        _ => "OpenRouter",
                    },
                    basis: e.plan.basis,
                    segments: e.plan.segments.clone(),
                    schedules: e.plan.schedules.clone(),
                    has_tiered_pricing: !e.plan.segments.is_empty() || !e.plan.schedules.is_empty(),
                    openrouter,
                }
            })
            .collect()
    }

    pub fn external_count(&self) -> usize {
        self.count_tier(TIER_EXTERNAL)
    }

    /// 展示名查询结果（含未命中原因）供审计与诊断使用；不参与计价或分组。
    /// 名称规则与名称数据见 [`crate::model_display`]。
    pub fn display_name_resolution_for(&self, model: &str) -> DisplayNameResolution {
        let base = self.model_stats.confirmed_base_for(model);
        self.display_names.resolve(model, base.as_deref())
    }

    /// 模型 ID 自身的随包规范名；不采用统计分组、显式别名或快照 canonical 映射。
    pub fn own_catalog_name_for(&self, model: &str) -> Option<String> {
        self.display_names.own_catalog_name(model)
    }

    /// 统计组内已确认别名自身的规范名；仅使用显式映射，不把同末段当身份证据。
    pub fn own_catalog_name_for_group(&self, model: &str) -> Option<String> {
        let key = self.model_stats.key_for(model);
        if self.display_names.own_catalog_name(&key).is_some() {
            return None;
        }
        self.model_stats
            .aliases_to(&key)
            .filter_map(|alias| {
                self.display_names
                    .own_catalog_name(alias)
                    .map(|name| (alias, name))
            })
            .min_by(|(a, _), (b, _)| a.cmp(b))
            .map(|(_, name)| name)
    }

    /// 按完整等价 ID 返回可信展示名；未命中返回 None，聚合保留原始 ID。
    ///
    /// 查询独立于报价索引：规范名称来自随程序发布的 `models.json`，快照中的
    /// 模型级名称（含无价条目）作为补充；身份由规范完整 ID、目录显式 canonical
    /// 关系或统计层已核实别名确认，名称相似、渠道数量与字典序都不参与。
    /// 真实冲突或确无依据时返回 None，原因见 [`Self::display_name_resolution_for`]。
    pub fn display_name_for(&self, model: &str) -> Option<String> {
        let resolution = self.display_name_resolution_for(model);
        if resolution.name.is_none() {
            log::debug!(
                target: "tokenscope::display_name",
                "保留原始模型 ID model={model} reason={reason} modelsdev={md} openrouter={or}",
                reason = resolution.reason.as_str(),
                md = resolution.modelsdev_status.as_str(),
                or = resolution.openrouter_status.as_str(),
            );
        }
        resolution.name
    }

    /// 不拿目录里的正常型号为 Antigravity CLI 未知模型占位符补名。
    pub fn display_name_for_agent(&self, agent: AgentKind, model: &str) -> Option<String> {
        if agent.is_unknown_model(model) {
            return None;
        }
        self.display_name_for(model)
    }

    /// 模型统计分组键：聚合、图表数据、模型下钻、CCS 日行展示与下钻指纹共用。
    /// 不参与逐条计价、请求身份或 CCS 覆盖桶取证。
    pub fn model_stats_key(&self, model: &str) -> String {
        self.model_stats.key_for(model)
    }

    /// v0.9.4 规范模型身份：保留为 CCS 覆盖证据；仅旧偏好的显式迁移读取旧键关系。
    ///
    /// 在结构身份键之上确认渠道别名，使同一模型版本的不同写法
    /// （`anthropic/claude-fable-5.2` 与 `claude-fable-5-2`）共享同一
    /// 覆盖身份。本规则不引入统计展示新增的渠道/计费档归并。按优先级：
    /// - (c) [`CONFIRMED_MODEL_ALIASES`] 里**已核实的别名对**：与价格目录
    ///   无关，候选增删/乱序/缺少快照都成立；
    /// - (a) 结构键本身等于某 models.dev 条目的完整 ID → 原样（本身即规范）；
    /// - (b) **无渠道前缀**的裸标识，其末段键（含变体结构）**精确**命中
    ///   **唯一** models.dev 模型 → 采用该模型的完整身份键。
    ///
    /// 其余一律保持结构键（宁可少合并，不可误合并）：不同版本（前缀回退不
    /// 参与确认）、不同变体、未确认渠道前缀、歧义裸末段（命中多个模型）、
    /// 空基名。
    ///
    /// 只从查询会话冻结的价格表派生：不改写历史库任何列；除 (c) 外快照缺失
    /// 时退化为结构身份。幂等：`canonical(raw) == canonical(identity_key(raw))`。
    pub fn canonical_identity_key(&self, model: &str) -> String {
        let id = crate::model_identity::ModelIdentity::parse(model);
        let structural = id.identity_key();
        if id.is_empty_key() {
            return structural;
        }
        if let Some((_, canonical)) = CONFIRMED_MODEL_ALIASES
            .iter()
            .find(|(alias, _)| *alias == structural)
        {
            return (*canonical).to_string();
        }
        let Some(group) = self.by_prefix.get(id.leaf_key().as_bytes()) else {
            return structural;
        };
        let mut trusted: Option<String> = None;
        for e in group {
            if e.tier != TIER_MODELSDEV {
                continue;
            }
            let key = crate::model_identity::ModelIdentity::parse(&e.display).identity_key();
            match &trusted {
                None => trusted = Some(key),
                Some(prev) if *prev == key => {}
                // 同末段命中多个可信模型：歧义，不确认。
                Some(_) => return structural,
            }
        }
        let Some(trusted) = trusted else {
            return structural;
        };
        if structural == trusted || id.namespace().is_none() {
            trusted
        } else {
            structural
        }
    }

    pub fn openrouter_count(&self) -> usize {
        self.count_tier(TIER_OPENROUTER)
    }

    pub fn modelsdev_count(&self) -> usize {
        self.count_tier(TIER_MODELSDEV)
    }

    /// SF10：存在**可解析费率路径**的候选数——复用后端费率语义：任一层
    /// （基础/分段/时间规则/period）存在显式 Fixed，或 cache_read 声明
    /// SameAsInput 且同层输入价可解析。明确 0 是有效价格；全部 Unknown
    /// 或输入价未知的 SameAsInput 不算。status/估算/列表共用本判定，
    /// 不在 status 复制第二套价算逻辑。
    fn resolvable_count(&self, tier: u8) -> usize {
        self.all_entries()
            .filter(|e| e.tier == tier && plan_has_resolvable_rate_path(&e.plan))
            .count()
    }

    /// SF10：主源（models.dev）有效候选数（存在可解析费率路径）。
    pub fn modelsdev_resolvable_count(&self) -> usize {
        self.resolvable_count(TIER_MODELSDEV)
    }

    /// SF10：补充源（OpenRouter）有效候选数。
    pub fn openrouter_resolvable_count(&self) -> usize {
        self.resolvable_count(TIER_OPENROUTER)
    }

    /// SF10：外置源有效候选数。
    pub fn external_resolvable_count(&self) -> usize {
        self.resolvable_count(TIER_EXTERNAL)
    }

    fn count_tier(&self, tier: u8) -> usize {
        self.all_entries().filter(|e| e.tier == tier).count()
    }

    /// 带进程内缓存的加载（M11）：三源签名一致直接复用，否则重建并写索引文件。
    /// 返回 (Pricing, 警告, 是否命中缓存)。
    /// SF03：任一来源读取失败时返回其余来源的降级结果 + 失败告警，且绝不
    /// 写内存缓存或磁盘索引（恢复可读后自动重新加载）。
    pub fn load_cached(
        external: Option<&Path>,
        modelsdev_snapshot: Option<&Path>,
        openrouter_snapshot: Option<&Path>,
        index_path: &Path,
    ) -> (std::sync::Arc<Pricing>, Vec<String>, bool) {
        let (pricing, _sig, warnings, hit) = Self::load_cached_revision(
            external,
            modelsdev_snapshot,
            openrouter_snapshot,
            index_path,
        );
        (pricing, warnings, hit)
    }

    /// SF04：同 [`Self::load_cached`]，另返回价格签名——作为价格修订号
    /// 进入查询快照（分页会话冻结价格版本，价格同步不影响旧分页）。
    pub fn load_cached_revision(
        external: Option<&Path>,
        modelsdev_snapshot: Option<&Path>,
        openrouter_snapshot: Option<&Path>,
        index_path: &Path,
    ) -> (std::sync::Arc<Pricing>, String, Vec<String>, bool) {
        Self::load_cached_with_revision(
            external,
            modelsdev_snapshot,
            openrouter_snapshot,
            index_path,
            &|p| std::fs::read(p),
        )
    }

    /// SF03：同 [`Self::load_cached`]，但来源读取可注入（测试复现
    /// PermissionDenied/共享占用等确定性故障）。
    pub fn load_cached_with(
        external: Option<&Path>,
        modelsdev_snapshot: Option<&Path>,
        openrouter_snapshot: Option<&Path>,
        index_path: &Path,
        reader: &dyn Fn(&Path) -> std::io::Result<Vec<u8>>,
    ) -> (std::sync::Arc<Pricing>, Vec<String>, bool) {
        let (pricing, _sig, warnings, hit) = Self::load_cached_with_revision(
            external,
            modelsdev_snapshot,
            openrouter_snapshot,
            index_path,
            reader,
        );
        (pricing, warnings, hit)
    }

    /// SF03/SF04：来源读取可注入，另返回签名（读取失败降级时签名为失败态，
    /// 不进入任何缓存键）。
    pub fn load_cached_with_revision(
        external: Option<&Path>,
        modelsdev_snapshot: Option<&Path>,
        openrouter_snapshot: Option<&Path>,
        index_path: &Path,
        reader: &dyn Fn(&Path) -> std::io::Result<Vec<u8>>,
    ) -> (std::sync::Arc<Pricing>, String, Vec<String>, bool) {
        // SF03：复用缓存前先读一次字节并验证 UTF-8，签名纳入内容摘要——
        // "旧成功缓存已在内存而文件随后不可读"不会被直接命中遮蔽；
        // 仅比较 mtime/size 或 File::exists 都不足够。
        let reads = read_sources(external, modelsdev_snapshot, openrouter_snapshot, reader);
        let sig = reads.sig();
        if reads.any_read_failed() {
            // 降级返回其余来源 + 失败告警；内存/磁盘成功缓存都不复用、
            // 也不被覆盖——恢复可读后（同内容摘要）立即回到健康缓存。
            let outcome = Self::build_from_reads(reads);
            debug_assert!(!outcome.cacheable);
            debug_assert!(!outcome.read_failure_warnings().is_empty());
            let warnings = outcome.warnings();
            return (std::sync::Arc::new(outcome.pricing), sig, warnings, false);
        }
        let mut guard = PRICE_CACHE.lock().unwrap();
        // D2：命中也返回持久化的诊断——降级状态必须随结果持续可见。
        if let Some((cached_sig, cached, cached_warnings)) = guard.as_ref()
            && cached_sig == &sig
        {
            return (cached.clone(), sig, cached_warnings.clone(), true);
        }
        // 索引文件命中（D2/F10 接线）：签名一致且版本为当前格式（R01：
        // v4/v5 可能携带错误的缓存价语义，拒绝读取、强制重建）→
        // 恢复价格候选（含诊断）；目录元数据仍必须通过 models.dev 完整校验。
        // 索引被拒时的重建原因（见下）随本次结果返回给调用方。
        let mut index_rebuild_note: Option<String> = None;
        if let Ok(Some(index)) = load_index(index_path)
            && index.v == INDEX_VERSION
            && index.sig == sig
        {
            // R06：当前版索引若携带非法数值（历史脏产物），不静默接受——
            // 视为失效，按来源重建并写回干净索引。
            // F05：plan 与旧扁平字段统一归一成完整计划后校验——不能只判断
            // Some(plan)；任一条目非法 → 整份索引按来源重建。
            let has_invalid = index
                .entries
                .iter()
                .any(|e| price_plan_invalid(&index_entry_plan(e)));
            // MP05：索引里的 prefix 必须能由保留的 display 原文重新推导——
            // 不一致说明索引写于其它匹配规则（或在传输中被改写），重建而非
            // 猜测（避免用"丢失符号的键"当边界信息）。
            let stale_keys = index
                .entries
                .iter()
                .any(|e| e.display.trim().is_empty() || match_key(&e.display) != e.prefix);
            // 复核修订：源文件加载时就被拒绝的空键条目（`provider/-._`）同样不得
            // 经索引恢复回到价格表——恢复入口复用同一校验，命中即整体重建，
            // 保证候选计数与诊断口径一致。
            let has_empty_key = index.entries.iter().any(|e| empty_model_key(&e.display));
            if !has_invalid && !stale_keys && !has_empty_key {
                let mut pricing = Self::from_index(&index);
                let mut modelsdev_avail = Self::availability_for(&reads.modelsdev);
                let mut openrouter_avail = Self::availability_for(&reads.openrouter);
                let modelsdev_snap = match reads.modelsdev.text.as_deref() {
                    Some(text) => match crate::modelsdev::parse_snapshot_text(text) {
                        Ok(snapshot) => {
                            // 旧价格索引无须升级：用同一签名下冻结的目录元数据恢复展示键。
                            pricing.model_stats =
                                model_stats::ModelStatsGrouping::from_snapshot(&snapshot);
                            Some(snapshot)
                        }
                        Err(_) => {
                            modelsdev_avail = model_display::SnapshotAvailability::LoadFailed;
                            None
                        }
                    },
                    None => None,
                };
                let openrouter_snap = match reads.openrouter.text.as_deref() {
                    Some(text) => match openrouter::parse_snapshot_text(text) {
                        Ok(snapshot) => Some(snapshot),
                        Err(_) => {
                            openrouter_avail = model_display::SnapshotAvailability::LoadFailed;
                            None
                        }
                    },
                    None => None,
                };
                pricing.display_names = model_display::NameCatalog::from_snapshots(
                    modelsdev_snap.as_ref(),
                    modelsdev_avail,
                    openrouter_snap.as_ref(),
                    openrouter_avail,
                );
                let arc = std::sync::Arc::new(pricing);
                *guard = Some((sig.clone(), arc.clone(), index.warnings.clone()));
                return (arc, sig, index.warnings, true);
            }
            index_rebuild_note = Some(if stale_keys {
                "价格索引匹配键与原始名称不一致，按来源重建".to_string()
            } else if has_empty_key {
                "价格索引含归一后为空的模型键条目，按来源重建".to_string()
            } else {
                "价格索引含非法单价条目，按来源重建".to_string()
            });
            // 落到下方重建路径——正常重建与非法索引回退共用同一缓存写入
            // 出口（cacheable 已由上方读取阶段保证）。
        }
        if let Some(note) = &index_rebuild_note {
            log::warn!("{note}");
        }
        let outcome = Self::build_from_reads(reads);
        debug_assert!(outcome.cacheable);
        let index = outcome.pricing.to_index(
            sig.clone(),
            jiff::Zoned::now().to_string(),
            outcome.diagnostics.clone(),
        );
        let mut warnings = outcome.diagnostics.clone();
        // 索引被拒后的重建原因随结果返回：降级状态必须对用户可见，不能只落日志。
        if let Some(note) = index_rebuild_note.take() {
            warnings.insert(0, note);
        }
        if let Err(e) = save_index(index_path, &index) {
            warnings.push(format!("价格索引写入失败（不影响统计）: {e:#}"));
        }
        let arc = std::sync::Arc::new(outcome.pricing);
        *guard = Some((sig.clone(), arc.clone(), warnings.clone()));
        (arc, sig, warnings, false)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn dec(value: &str) -> Decimal {
        Decimal::parse_input(value).unwrap()
    }

    /// 测试用固定"事件时间"（历史时刻，绝不读当前墙上时钟）。
    fn at() -> jiff::Timestamp {
        "2026-01-05T10:00:00Z".parse().unwrap()
    }

    /// 生产同款签名（三源未配置）：供旧索引 fixture 使用，证明重建只由
    /// 版本检查触发（SF03 起签名 = 路径 + 内容摘要/读取健康状态）。
    fn prod_sig_none_sources() -> String {
        read_sources(None, None, None, &|_| Ok(Vec::new())).sig()
    }

    fn counts(input: u64, output: u64, cw: u64, cr: u64) -> TokenCounts {
        TokenCounts {
            input,
            output,
            cache_write: cw,
            cache_read: cr,
            cache_write_5m: 0,
            cache_write_1h: 0,
            cache_write_split_known: false,
        }
    }

    fn write(dir: &std::path::Path, name: &str, body: &str) -> std::path::PathBuf {
        std::fs::create_dir_all(dir).unwrap();
        let p = dir.join(name);
        std::fs::write(&p, body).unwrap();
        p
    }

    #[test]
    fn test_pricing_normalize() {
        // Task 2A + MP01：归一化保留 vendor/ 渠道结构，模型片段做等价化
        // （转小写 + 删除 `-` `.` `_`）；匹配键另取末段等价键。
        assert_eq!(
            normalize_model_id("Anthropic/Claude-Sonnet-4.5"),
            "anthropic/claudesonnet45"
        );
        assert_eq!(
            normalize_model_id("claude-sonnet-4-5-20250929"),
            "claudesonnet4520250929"
        );
        assert_eq!(normalize_model_id("Tencent/HY3:free"), "tencent/hy3:free");
        assert_eq!(normalize_model_id("GPT-5.6-Sol"), "gpt56sol");
        // 末段提取：最后一个 `/` 之后。
        assert_eq!(
            match_key("nano-gpt/qwen/qwen3.8-27b:thinking"),
            "qwen3827b:thinking"
        );
        assert_eq!(match_key("anthropic/claude-sonnet-4.5"), "claudesonnet45");
        assert_eq!(match_key("claude-sonnet-4-5"), "claudesonnet45");
    }

    #[test]
    fn test_pricing_known_model() {
        let p = fixture_pricing()
            .lookup("claude-sonnet-4-5-20250929")
            .unwrap();
        assert_eq!(p.plan.base.input, Some(dec("3.0")));
        assert_eq!(p.plan.base.output, Some(dec("15.0")));
        let p = fixture_pricing()
            .lookup("Claude-Sonnet-4-20250514")
            .unwrap();
        assert_eq!(p.plan.base.input, Some(dec("3.0")));
    }

    #[test]
    fn test_pricing_longest_prefix() {
        let p = fixture_pricing().lookup("gpt-5.6-luna").unwrap();
        assert_eq!(p.plan.base.input, Some(dec("0.2")));
        assert_eq!(
            fixture_pricing()
                .lookup("gpt-5.6-sol")
                .unwrap()
                .plan
                .base
                .input,
            Some(dec("4.0"))
        );
        assert_eq!(
            fixture_pricing()
                .lookup("gpt-5.4-nano")
                .unwrap()
                .plan
                .base
                .input,
            Some(dec("0.2"))
        );
        assert_eq!(
            fixture_pricing()
                .lookup("claude-opus-4-5-20251101")
                .unwrap()
                .plan
                .base
                .input,
            Some(dec("5.0"))
        );
        assert_eq!(
            fixture_pricing()
                .lookup("claude-opus-4-20250514")
                .unwrap()
                .plan
                .base
                .input,
            Some(dec("15.0"))
        );
        assert_eq!(
            fixture_pricing()
                .lookup("deepseek-v4-flash-0731")
                .unwrap()
                .plan
                .base
                .input,
            Some(dec("0.3"))
        );
        assert_eq!(
            fixture_pricing()
                .lookup("grok-4.5-build")
                .unwrap()
                .plan
                .base
                .input,
            Some(dec("2.0"))
        );
        assert_eq!(
            fixture_pricing()
                .lookup("grok-4-1-fast-reasoning")
                .unwrap()
                .plan
                .base
                .input,
            Some(dec("0.2"))
        );
    }

    #[test]
    fn test_pricing_normalize_matches_dot_naming() {
        // OpenRouter 点号命名经归一化后命中 fixture 表（反之亦然）。
        assert_eq!(
            fixture_pricing()
                .lookup("anthropic/claude-sonnet-4.5")
                .unwrap()
                .plan
                .base
                .input,
            Some(dec("3.0"))
        );
    }

    #[test]
    fn test_fixture_price_columns_are_not_swapped() {
        // Task 4（P1）：价格表 (prefix, input, output, cache_write, cache_read)，
        // gpt/grok 家族此前把缓存读价填进了缓存写列。逐字段直接断言
        // ModelPrice（不经费用反推），证据 = models.dev 权威快照 + OpenAI
        // prompt-caching 文档（写 1.25×、读 0.1×）。
        let gpt56 = fixture_pricing().lookup("gpt-5.6-sol").unwrap();
        assert_eq!(gpt56.plan.base.input, Some(dec("4.0")));
        assert_eq!(gpt56.plan.base.output, Some(dec("20.0")));
        assert_eq!(
            gpt56.plan.base.cache_write,
            Some(dec("5.0")),
            "缓存写 = 1.25×input"
        );
        assert_eq!(
            gpt56.plan.base.cache_read,
            Some(dec("0.4")),
            "缓存读 = 0.1×input"
        );
        let luna = fixture_pricing().lookup("gpt-5.6-luna").unwrap();
        assert_eq!(luna.plan.base.cache_write, Some(dec("0.25")));
        assert_eq!(luna.plan.base.cache_read, Some(dec("0.02")));
        let gpt55 = fixture_pricing().lookup("gpt-5.5").unwrap();
        assert_eq!(
            gpt55.plan.base.cache_write,
            Some(dec("0.0")),
            "GPT-5.6 之前无写计费"
        );
        assert_eq!(
            gpt55.plan.base.cache_read,
            Some(dec("0.5")),
            "读价在第三列被填反过"
        );
        let grok4 = fixture_pricing().lookup("grok-4").unwrap();
        assert_eq!(grok4.plan.base.cache_write, Some(dec("0.0")));
        assert_eq!(grok4.plan.base.cache_read, Some(dec("0.75")));
        // Claude 家族顺序一直正确（对照 aihubmix/claude-opus-4-5）。
        let opus = fixture_pricing().lookup("claude-opus-4-5").unwrap();
        assert_eq!(opus.plan.base.cache_write, Some(dec("6.25")));
        assert_eq!(opus.plan.base.cache_read, Some(dec("0.5")));
    }

    #[test]
    fn test_fixture_gpt_cache_read_write_values() {
        // 费率结构防线：无写计费家族 cr = 0.1×input 且 cw = 0；
        // 5.6+ 家族 cw = 1.25×input 且 cr = 0.1×input。
        let no_write = [
            ("gpt-5.5", dec("5.0")),
            ("gpt-5.4", dec("2.5")),
            ("gpt-5.3-codex", dec("1.75")),
            ("gpt-5.2", dec("1.75")),
            ("gpt-5.1", dec("1.25")),
            ("gpt-5", dec("1.25")),
            ("gpt-5-mini", dec("0.25")),
            ("gpt-5-nano", dec("0.05")),
        ];
        for (prefix, input) in no_write {
            let p = fixture_pricing().lookup(prefix).unwrap();
            assert_eq!(
                p.plan.base.cache_write,
                Some(dec("0.0")),
                "{prefix} 无写计费"
            );
            assert!(
                p.plan
                    .base
                    .cache_read
                    .resolve_direct()
                    .is_some_and(|v| v == input.checked_mul(&dec("0.1")).unwrap()),
                "{prefix} 缓存读 = 0.1×input"
            );
        }
        for (prefix, input) in [
            ("gpt-5.6", dec("4.0")),
            ("gpt-5.6-luna", dec("0.2")),
            ("gpt-5.6-terra", dec("2.0")),
        ] {
            let p = fixture_pricing().lookup(prefix).unwrap();
            assert!(
                p.plan
                    .base
                    .cache_write
                    .resolve_direct()
                    .is_some_and(|v| v == input.checked_mul(&dec("1.25")).unwrap()),
                "{prefix} 写 = 1.25×input"
            );
            assert!(
                p.plan
                    .base
                    .cache_read
                    .resolve_direct()
                    .is_some_and(|v| v == input.checked_mul(&dec("0.1")).unwrap()),
                "{prefix} 读 = 0.1×input"
            );
        }
    }

    #[test]
    fn test_fixture_lookup_longest_prefix_boundary() {
        // Task 4：前缀命中必须有词元边界——"gpt-50" 不得命中 "gpt-5"。
        assert!(fixture_pricing().lookup("gpt-50").is_none());
        assert!(fixture_pricing().lookup("gpt-50-mini").is_none());
        // 合法前缀不受影响（分隔符后缀仍命中）。
        assert!(fixture_pricing().lookup("gpt-5.6-sol").is_some());
        assert!(
            fixture_pricing()
                .lookup("claude-sonnet-4-5-20250929")
                .is_some()
        );
        assert!(fixture_pricing().lookup("grok-4.20-0309").is_some());
    }

    /// Task 1：内置表已删除——测试用 fixture 表替代（tier 走 models.dev，
    /// 语义与主源一致；覆盖旧测试引用的全部模型）。
    fn fixture_pricing() -> Pricing {
        let mut p = Pricing::empty();
        for (prefix, i, o, cw, cr) in [
            (
                "claude-opus-5",
                dec("5.0"),
                dec("25.0"),
                Some(dec("6.25")),
                Some(dec("0.5")),
            ),
            (
                "claude-opus-4-5",
                dec("5.0"),
                dec("25.0"),
                Some(dec("6.25")),
                Some(dec("0.5")),
            ),
            (
                "claude-opus-4",
                dec("15.0"),
                dec("75.0"),
                Some(dec("18.75")),
                Some(dec("1.5")),
            ),
            (
                "claude-sonnet-4-5",
                dec("3.0"),
                dec("15.0"),
                Some(dec("3.75")),
                Some(dec("0.3")),
            ),
            (
                "claude-sonnet-4",
                dec("3.0"),
                dec("15.0"),
                Some(dec("3.75")),
                Some(dec("0.3")),
            ),
            (
                "deepseek-v4-flash",
                dec("0.3"),
                dec("1.2"),
                Some(dec("0.006")),
                Some(dec("0.0")),
            ),
            ("grok-4.5", dec("2.0"), dec("6.0"), Some(dec("0.3")), None),
            (
                "grok-4-1-fast",
                dec("0.2"),
                dec("0.5"),
                Some(dec("0.05")),
                None,
            ),
            (
                "gpt-5.6",
                dec("4.0"),
                dec("20.0"),
                Some(dec("5.0")),
                Some(dec("0.4")),
            ),
            (
                "gpt-5.6-luna",
                dec("0.2"),
                dec("1.2"),
                Some(dec("0.25")),
                Some(dec("0.02")),
            ),
            (
                "gpt-5.6-terra",
                dec("2.0"),
                dec("12.0"),
                Some(dec("2.5")),
                Some(dec("0.2")),
            ),
            (
                "gpt-5.5",
                dec("5.0"),
                dec("30.0"),
                Some(dec("0.0")),
                Some(dec("0.5")),
            ),
            (
                "gpt-5.4-nano",
                dec("0.2"),
                dec("1.25"),
                Some(dec("0.0")),
                Some(dec("0.02")),
            ),
            (
                "gpt-5.4",
                dec("2.5"),
                dec("15.0"),
                Some(dec("0.0")),
                Some(dec("0.25")),
            ),
            (
                "gpt-5.3-codex",
                dec("1.75"),
                dec("14.0"),
                Some(dec("0.0")),
                Some(dec("0.175")),
            ),
            (
                "gpt-5.2",
                dec("1.75"),
                dec("14.0"),
                Some(dec("0.0")),
                Some(dec("0.175")),
            ),
            (
                "gpt-5.1",
                dec("1.25"),
                dec("10.0"),
                Some(dec("0.0")),
                Some(dec("0.125")),
            ),
            (
                "gpt-5-mini",
                dec("0.25"),
                dec("2.0"),
                Some(dec("0.0")),
                Some(dec("0.025")),
            ),
            (
                "gpt-5-nano",
                dec("0.05"),
                dec("0.4"),
                Some(dec("0.0")),
                Some(dec("0.005")),
            ),
            (
                "gpt-5",
                dec("1.25"),
                dec("10.0"),
                Some(dec("0.0")),
                Some(dec("0.125")),
            ),
            (
                "grok-4",
                dec("3.0"),
                dec("15.0"),
                Some(dec("0.0")),
                Some(dec("0.75")),
            ),
            (
                "grok-4.20",
                dec("1.25"),
                dec("2.5"),
                Some(dec("0.0")),
                Some(dec("0.2")),
            ),
            (
                "grok-3-mini",
                dec("0.25"),
                dec("0.5"),
                Some(dec("0.0")),
                Some(dec("0.075")),
            ),
            (
                "grok-3",
                dec("3.0"),
                dec("15.0"),
                Some(dec("0.0")),
                Some(dec("0.75")),
            ),
        ] {
            p.add_entry(Entry {
                prefix: normalize_model_id(prefix),
                display: prefix.to_string(),
                name: None,
                plan: PricePlan {
                    base: PriceRates {
                        cache_write_tiers: None,
                        input: RateSpec::Fixed(i),
                        output: RateSpec::Fixed(o),
                        cache_write: RateSpec::fixed_or_unknown(cw),
                        cache_read: RateSpec::fixed_or_unknown(cr),
                    },
                    ..Default::default()
                },
                tier: TIER_MODELSDEV,
            });
        }
        p
    }

    /// Task 1 fixture：三段上下文价格计划（Claude 1M 长上下文样式）。
    fn tiered_plan() -> PricePlan {
        PricePlan {
            basis: Some(PricingBasis::PromptTokens),
            application: Some(PricingApplication::WholeRequest),
            schedules: Vec::new(),
            base: PriceRates {
                cache_write_tiers: None,
                input: RateSpec::Fixed(dec("3.0")),
                output: RateSpec::Fixed(dec("15.0")),
                cache_write: RateSpec::Fixed(dec("3.75")),
                cache_read: RateSpec::Fixed(dec("0.3")),
            },
            segments: vec![
                PriceSegment {
                    label: Some("long".into()),
                    min_tokens: 200_000,
                    max_tokens: Some(1_000_000),
                    prices: PriceRates {
                        cache_write_tiers: None,
                        input: RateSpec::Fixed(dec("6.0")),
                        output: RateSpec::Fixed(dec("22.5")),
                        cache_write: RateSpec::Fixed(dec("7.5")),
                        cache_read: RateSpec::Fixed(dec("0.6")),
                    },
                },
                PriceSegment {
                    label: Some("ultra".into()),
                    min_tokens: 1_000_000,
                    max_tokens: None,
                    prices: PriceRates {
                        input: RateSpec::Fixed(dec("9.0")),
                        output: RateSpec::Fixed(dec("30.0")),
                        cache_write: RateSpec::Fixed(dec("11.25")),
                        cache_read: RateSpec::Fixed(dec("0.9")),
                        cache_write_tiers: None,
                    },
                },
            ],
        }
    }

    #[test]
    fn test_pricing_segment_selection_boundaries() {
        let plan = tiered_plan();
        // 下界、界内、上界前、最后一档。
        assert!(select_segment(&plan, 0).is_none(), "低于第一段 → 基础价");
        assert!(select_segment(&plan, 200_000).is_some(), "[min, max) 左闭");
        assert!(select_segment(&plan, 999_999).is_some());
        assert_eq!(
            select_segment(&plan, 1_000_000).unwrap().label.as_deref(),
            Some("ultra")
        );
        assert_eq!(
            select_segment(&plan, 1_000_001).unwrap().label.as_deref(),
            Some("ultra"),
            "无上限段覆盖之后所有 basis 值"
        );
        // 计划 fixture：三段 [0,100000) [100000,272001) [272001,None)。
        let plan3 = PricePlan {
            base: PriceRates {
                cache_write_tiers: None,
                input: RateSpec::Fixed(dec("1.0")),
                ..Default::default()
            },
            segments: vec![
                PriceSegment {
                    label: Some("short".into()),
                    min_tokens: 0,
                    max_tokens: Some(100_000),
                    prices: PriceRates {
                        cache_write_tiers: None,
                        input: RateSpec::Fixed(dec("2.0")),
                        ..Default::default()
                    },
                },
                PriceSegment {
                    label: Some("mid".into()),
                    min_tokens: 100_000,
                    max_tokens: Some(272_001),
                    prices: PriceRates {
                        cache_write_tiers: None,
                        input: RateSpec::Fixed(dec("4.0")),
                        ..Default::default()
                    },
                },
                PriceSegment {
                    label: Some("long".into()),
                    min_tokens: 272_001,
                    max_tokens: None,
                    prices: PriceRates {
                        cache_write_tiers: None,
                        input: RateSpec::Fixed(dec("8.0")),
                        ..Default::default()
                    },
                },
            ],
            ..Default::default()
        };
        assert_eq!(
            select_segment(&plan3, 0).unwrap().label.as_deref(),
            Some("short"),
            "下界 0 命中第一段"
        );
        assert_eq!(
            select_segment(&plan3, 99_999).unwrap().label.as_deref(),
            Some("short")
        );
        assert_eq!(
            select_segment(&plan3, 100_000).unwrap().label.as_deref(),
            Some("mid"),
            "边界 100000 只命中后一段"
        );
        assert_eq!(
            select_segment(&plan3, 272_000).unwrap().label.as_deref(),
            Some("mid")
        );
        assert_eq!(
            select_segment(&plan3, 272_001).unwrap().label.as_deref(),
            Some("long"),
            "272001 命中最后一档"
        );
        assert_eq!(
            select_segment(&plan3, u64::MAX).unwrap().label.as_deref(),
            Some("long"),
            "最后一档覆盖其后所有值"
        );
    }

    #[test]
    fn test_pricing_segment_validation_rejects_bad_rules() {
        let mut plan = tiered_plan();
        // 重叠：第二段 min 低于第一段 max。
        plan.segments[1].min_tokens = 500_000;
        assert!(validate_price_plan(&plan).is_err());
        // 反向：max <= min。
        let mut plan = tiered_plan();
        plan.segments[0].max_tokens = Some(100_000);
        assert!(validate_price_plan(&plan).is_err());
        // 空洞：第二段 min > 第一段 max。
        let mut plan = tiered_plan();
        plan.segments[1].min_tokens = 2_000_000;
        assert!(validate_price_plan(&plan).is_err());
        // 非单调：分段乱序（无上限段在前）。
        let mut plan = tiered_plan();
        plan.segments.swap(0, 1);
        assert!(validate_price_plan(&plan).is_err());
        // 无上限段后不允许再有分段。
        let mut plan = tiered_plan();
        plan.segments.push(PriceSegment {
            label: Some("after".into()),
            min_tokens: 2_000_000,
            max_tokens: None,
            prices: PriceRates::default(),
        });
        assert!(validate_price_plan(&plan).is_err());
        // 负价格。
        let mut plan = tiered_plan();
        plan.base.input = RateSpec::Fixed(dec("-1.0"));
        assert!(validate_price_plan(&plan).is_err());
        // 分段内负价格同样拒绝。
        let mut plan = tiered_plan();
        plan.segments[0].prices.cache_read = RateSpec::Fixed(dec("-0.5"));
        assert!(validate_price_plan(&plan).is_err());
        // 合法计划通过。
        assert!(validate_price_plan(&tiered_plan()).is_ok());
    }

    #[test]
    fn test_pricing_segment_effective_rates_fallback() {
        // 分段只覆盖 input：output/cache 回退基础价；显式 0 不回退。
        let plan = PricePlan {
            basis: Some(PricingBasis::PromptTokens),
            application: Some(PricingApplication::WholeRequest),
            base: PriceRates {
                cache_write_tiers: None,
                input: RateSpec::Fixed(dec("3.0")),
                output: RateSpec::Fixed(dec("15.0")),
                cache_write: RateSpec::Fixed(dec("3.75")),
                cache_read: RateSpec::Fixed(dec("0.3")),
            },
            schedules: Vec::new(),
            segments: vec![PriceSegment {
                label: Some("input-only".into()),
                min_tokens: 200_000,
                max_tokens: None,
                prices: PriceRates {
                    cache_write_tiers: None,
                    input: RateSpec::Fixed(dec("6.0")),
                    output: RateSpec::Unknown, // 沿用基础 15.0
                    cache_write: RateSpec::Fixed(dec("0.0")), // 显式免费，不回退
                    cache_read: RateSpec::Unknown,
                },
            }],
        };
        let seg = select_segment(&plan, 300_000).unwrap();
        let r = effective_rates(&plan, None, Some(seg)).rates;
        assert_eq!(r.input, Some(dec("6.0")));
        assert_eq!(r.output, Some(dec("15.0")), "分段缺 output → 沿用基础");
        assert_eq!(r.cache_write, Some(dec("0.0")), "显式 0 不回退");
        assert_eq!(r.cache_read, Some(dec("0.3")));
        // 基础价也缺失的分量 → None（估算时进 unknown）。
        let plan2 = PricePlan {
            base: PriceRates {
                cache_write_tiers: None,
                input: RateSpec::Fixed(dec("3.0")),
                ..Default::default()
            },
            segments: vec![],
            ..Default::default()
        };
        let r2 = effective_rates(&plan2, None, None).rates;
        assert_eq!(r2.input, Some(dec("3.0")));
        assert_eq!(r2.output, None, "无基础价 → unknown");
    }

    #[test]
    fn test_pricing_segment_estimate_end_to_end() {
        // 无来源入口时 estimate 走分段：basis = prompt = input + cw + cr。
        let mut p = Pricing::empty();
        p.add_entry(Entry {
            prefix: normalize_model_id("tiered-model"),
            display: "tiered-model".into(),
            name: None,
            plan: tiered_plan(),
            tier: TIER_MODELSDEV,
        });
        let counts = |input: u64, cw: u64, cr: u64, output: u64| TokenCounts {
            input,
            output,
            cache_write: cw,
            cache_read: cr,
            cache_write_5m: 0,
            cache_write_1h: 0,
            cache_write_split_known: false,
        };
        // 低于阈值 → 基础价：200_000 前的 (100, 0, 0, 50)。
        let e1 = p
            .estimate("tiered-model", &counts(100, 0, 0, 50), at())
            .unwrap();
        assert_eq!(e1.cost, dec("0.00105"));
        // 恰好等于阈值 200_000 → 命中 long 段：prompt = 200_000。
        let e2 = p
            .estimate(
                "tiered-model",
                &counts(100_000, 50_000, 50_000, 1_000),
                at(),
            )
            .unwrap();
        assert_eq!(e2.cost, dec("1.0275"));
        // 1_000_000 → ultra 段。
        let e3 = p
            .estimate("tiered-model", &counts(1_000_000, 0, 0, 10), at())
            .unwrap();
        assert_eq!(e3.cost, dec("9.0003"));
    }

    #[test]
    fn test_pricing_segment_no_rate_is_unknown_not_zero() {
        // 无基础价且未命中分段：token 进 unknown（complete=false），
        // 不按 0 计费（不变量 5/6）。
        let mut p = Pricing::empty();
        p.add_entry(Entry {
            prefix: normalize_model_id("no-base-model"),
            display: "no-base-model".into(),
            name: None,
            plan: PricePlan {
                basis: Some(PricingBasis::PromptTokens),
                application: Some(PricingApplication::WholeRequest),
                base: PriceRates::default(),
                schedules: Vec::new(),
                segments: vec![PriceSegment {
                    label: Some(">200K".into()),
                    min_tokens: 200_000,
                    max_tokens: None,
                    prices: PriceRates {
                        cache_write_tiers: None,
                        input: RateSpec::Fixed(dec("6.0")),
                        output: RateSpec::Fixed(dec("22.5")),
                        cache_write: RateSpec::Fixed(dec("7.5")),
                        cache_read: RateSpec::Fixed(dec("0.6")),
                    },
                }],
            },
            tier: TIER_MODELSDEV,
        });
        let e = p
            .estimate("no-base-model", &counts(100, 10, 0, 0), at())
            .unwrap();
        assert!(!e.complete, "缺价且未命中分段 → 不完整，不得当免费");
        assert_eq!(e.unknown.input, 100);
        assert_eq!(e.unknown.output, 10);
        assert_eq!(e.cost, dec("0.0"));
        // 命中分段后正常计价。
        let e2 = p
            .estimate("no-base-model", &counts(200_000, 0, 0, 0), at())
            .unwrap();
        assert!(e2.complete, "命中分段且有价 → 完整");
        assert_eq!(e2.cost, dec("1.2"));
    }

    /// Task 2A fixture：同末段模型名的两个渠道候选（A 贵、B 便宜）。
    fn candidate_pricing() -> Pricing {
        let mut p = Pricing::empty();
        for (raw, i, o, cw, cr) in [
            (
                "nano-gpt/qwen/qwen3.8-27b-obliterated:thinking",
                dec("8.0"),
                dec("40.0"),
                dec("10.0"),
                dec("0.8"),
            ),
            (
                "other-channel/qwen/qwen3.8-27b-obliterated:thinking",
                dec("2.0"),
                dec("10.0"),
                dec("2.5"),
                dec("0.2"),
            ),
        ] {
            p.add_entry(Entry {
                prefix: match_key(raw),
                display: raw.to_string(),
                name: None,
                plan: PricePlan {
                    base: PriceRates {
                        cache_write_tiers: None,
                        input: RateSpec::Fixed(i),
                        output: RateSpec::Fixed(o),
                        cache_write: RateSpec::Fixed(cw),
                        cache_read: RateSpec::Fixed(cr),
                    },
                    ..Default::default()
                },
                tier: TIER_OPENROUTER,
            });
        }
        p
    }

    #[test]
    fn test_pricing_candidate_selection() {
        // 1) 两个渠道末段完整相同，候选都能被找到；本请求条件下最高费用
        //    的渠道 A 胜出（保守估算），元数据可解释选择原因。
        let p = candidate_pricing();
        let est = p
            .estimate(
                "nano-gpt/qwen/qwen3.8-27b-obliterated:thinking",
                &counts(1_000_000, 0, 0, 0),
                at(),
            )
            .unwrap();
        let m = est.matched.as_ref().expect("命中必须有元数据");
        assert_eq!(m.candidate_count, 2, "两个渠道都进入候选");
        assert_eq!(m.raw_key, "nano-gpt/qwen/qwen3.8-27b-obliterated:thinking");
        assert_eq!(m.channel.as_deref(), Some("nano-gpt"));
        assert_eq!(m.source, "openrouter");
        assert_eq!(m.match_mode, MatchMode::Full);
        assert_eq!(m.reason, "highest_complete_cost");
        assert_eq!(m.matched_key, "qwen3827bobliterated:thinking");
        assert_eq!(est.cost, dec("8"));
        // 查询另一渠道：同一候选组，仍是 A 胜出。
        let est = p
            .estimate(
                "other-channel/qwen/qwen3.8-27b-obliterated:thinking",
                &counts(1_000_000, 0, 0, 0),
                at(),
            )
            .unwrap();
        assert_eq!(
            est.matched.as_ref().unwrap().raw_key,
            "nano-gpt/qwen/qwen3.8-27b-obliterated:thinking"
        );

        // 2) 候选按请求条件（basis token + 分段）逐一计价后裁决：
        //    小请求平价贵者胜，大请求分段渠道反超。
        let mut p2 = Pricing::empty();
        p2.add_entry(Entry {
            prefix: match_key("chan-a/mix"),
            display: "chan-a/mix".into(),
            name: None,
            plan: PricePlan {
                base: PriceRates {
                    cache_write_tiers: None,
                    input: RateSpec::Fixed(dec("8.0")),
                    ..Default::default()
                },
                ..Default::default()
            },
            tier: TIER_OPENROUTER,
        });
        p2.add_entry(Entry {
            prefix: match_key("chan-b/mix"),
            display: "chan-b/mix".into(),
            name: None,
            plan: PricePlan {
                base: PriceRates {
                    cache_write_tiers: None,
                    input: RateSpec::Fixed(dec("2.0")),
                    ..Default::default()
                },
                segments: vec![PriceSegment {
                    label: Some(">100K".into()),
                    min_tokens: 100_000,
                    max_tokens: None,
                    prices: PriceRates {
                        cache_write_tiers: None,
                        input: RateSpec::Fixed(dec("20.0")),
                        ..Default::default()
                    },
                }],
                ..Default::default()
            },
            tier: TIER_OPENROUTER,
        });
        let est = p2
            .estimate("chan-a/mix", &counts(50_000, 0, 0, 0), at())
            .unwrap();
        assert_eq!(est.matched.as_ref().unwrap().raw_key, "chan-a/mix");
        assert_eq!(est.cost, dec("0.4"));
        let est = p2
            .estimate("chan-a/mix", &counts(200_000, 0, 0, 0), at())
            .unwrap();
        assert_eq!(
            est.matched.as_ref().unwrap().raw_key,
            "chan-b/mix",
            "大请求时分段渠道更贵 → 保守取 B"
        );
        assert_eq!(est.cost, dec("4"));

        // 3) 完整匹配优先于前缀匹配（分阶段：完整命中时前缀不参与）。
        let mut p3 = Pricing::empty();
        for (key, disp) in [
            (
                "qwen3827bobliterated:thinking",
                "qwen3.8-27b-obliterated:thinking",
            ),
            ("qwen3827b", "qwen3.8-27b"),
        ] {
            p3.add_entry(Entry {
                prefix: key.to_string(),
                display: disp.to_string(),
                name: None,
                plan: PricePlan {
                    base: PriceRates {
                        cache_write_tiers: None,
                        input: RateSpec::Fixed(dec("3.0")),
                        ..Default::default()
                    },
                    ..Default::default()
                },
                tier: TIER_OPENROUTER,
            });
        }
        let est = p3
            .estimate(
                "qwen3.8-27b-obliterated:thinking",
                &counts(1_000, 0, 0, 0),
                at(),
            )
            .unwrap();
        let m = est.matched.as_ref().unwrap();
        assert_eq!(m.matched_key, "qwen3827bobliterated:thinking");
        assert_eq!(m.match_mode, MatchMode::Full);

        // 4) 有边界前缀：`qwen3.8-27b` 命中 `qwen3.8-27b-instruct`，
        //    不得命中 `qwen3.8-27b2`。
        let est = p3
            .estimate("qwen3.8-27b-instruct", &counts(1_000, 0, 0, 0), at())
            .unwrap();
        let m = est.matched.as_ref().unwrap();
        assert_eq!(m.matched_key, "qwen3827b");
        assert_eq!(m.match_mode, MatchMode::Prefix);
        assert!(
            p3.estimate("qwen3.8-27b2", &counts(1_000, 0, 0, 0), at())
                .is_none(),
            "无词元边界的前缀不得命中"
        );

        // 5) 命中元数据可序列化（tooltip/breakdown 载体）。
        let json = serde_json::to_string(&m).unwrap();
        assert!(json.contains("\"matched_key\":\"qwen3827b\""));
        assert!(json.contains("\"match_mode\":\"prefix\""));
        assert!(json.contains("\"source\":\"openrouter\""));
    }

    #[test]
    fn test_pricing_modelsdev_tier() {
        // Task 2：快照分段 → PricePlan；合法规则参与计价，非法规则防御性
        // 丢弃分段只留基础价并给出诊断。
        use crate::modelsdev::{Snapshot, SnapshotEntry, SnapshotSegment};
        let dir = std::env::temp_dir().join(format!("tokenscope-pmd-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let snap = dir.join("pricing-modelsdev.json");
        let seg = |min: u64, max: Option<u64>, input: Decimal| SnapshotSegment {
            label: Some(format!(">{min}")),
            min_tokens: min,
            max_tokens: max,
            output: Some(input.checked_mul(&dec("4")).unwrap()),
            cache_read: Some(input.checked_mul_pow10(-1).unwrap()),
            cache_write: Some(input.checked_mul(&dec("1.25")).unwrap()),
            input: Some(input),
            cache_write_5m: None,
            cache_write_1h: None,
        };
        let snapshot = Snapshot {
            v: 3,
            synced_at: "t".into(),
            names: Vec::new(),
            entries: vec![
                SnapshotEntry {
                    id: "prov/tiered".into(),
                    name: None,
                    canonical_model_id: None,
                    input: Some(dec("4.0")),
                    output: Some(dec("20.0")),
                    cache_read: Some(dec("0.4")),
                    cache_write: Some(dec("5.0")),
                    cache_write_5m: None,
                    cache_write_1h: None,
                    segments: vec![seg(272_001, None, dec("8"))],
                },
                // 反向区间：非法 → 仅保留基础价 + warning
                SnapshotEntry {
                    id: "prov/bad-seg".into(),
                    name: None,
                    canonical_model_id: None,
                    input: Some(dec("1.0")),
                    output: Some(dec("2.0")),
                    cache_read: None,
                    cache_write: None,
                    cache_write_5m: None,
                    cache_write_1h: None,
                    segments: vec![seg(100_000, Some(50_000), dec("9"))],
                },
            ],
        };
        std::fs::write(&snap, serde_json::to_string(&snapshot).unwrap()).unwrap();
        let (p, warnings) = Pricing::load(None, Some(&snap), None);
        assert_eq!(warnings.len(), 1, "warnings: {warnings:?}");
        assert!(warnings[0].contains("bad-seg"));
        // 272000 → 基础档；272001 → 高档。
        let est = p
            .estimate("prov/tiered", &counts(272_000, 0, 0, 0), at())
            .unwrap();
        assert_eq!(est.cost, dec("1.088"));
        let est = p
            .estimate("prov/tiered", &counts(272_001, 0, 0, 0), at())
            .unwrap();
        assert_eq!(est.cost, dec("2.176008"));
        // 非法分段的条目仍按基础价计价。
        let est = p
            .estimate("prov/bad-seg", &counts(100_000, 0, 0, 0), at())
            .unwrap();
        assert_eq!(est.cost, dec("0.1"));
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_pricing_openrouter_override() {
        // Task 3：OpenRouter override 按 inclusive 下界命中——
        // 271999 基础价，272000 即命中第一档，1000000 命中第二档。
        use crate::openrouter::{Snapshot, SnapshotEntry, SnapshotOverride};
        let dir = std::env::temp_dir().join(format!("tokenscope-por-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let snap = dir.join("pricing-openrouter.json");
        let ov = |min: u64, prompt: &str, cr: Option<Decimal>| SnapshotOverride {
            min_prompt_tokens: min,
            prompt: Some(prompt.parse().unwrap()),
            completion: Some(prompt.parse().unwrap()),
            cache_read: cr,
            cache_write: None,
        };
        let snapshot = Snapshot {
            v: 2,
            synced_at: "t".into(),
            entries: vec![SnapshotEntry {
                id: "prov/long".into(),
                name: None,
                prompt: Some(dec("0.000004")),
                completion: Some(dec("0.00002")),
                cache_read: None,
                cache_write: None,
                overrides: vec![
                    ov(272_000, "0.000006", Some(dec("0.0000006"))),
                    ov(1_000_000, "0.000008", None),
                ],
            }],
            names: Vec::new(),
        };
        std::fs::write(&snap, serde_json::to_string(&snapshot).unwrap()).unwrap();
        let (p, warnings) = Pricing::load(None, None, Some(&snap));
        assert!(warnings.is_empty(), "warnings: {warnings:?}");
        // 271999 → 基础档（4 USD/Mtok）。
        let est = p
            .estimate("prov/long", &counts(271_999, 0, 0, 0), at())
            .unwrap();
        assert_eq!(est.cost, dec("1.087996"));
        // 272000 → 第一档（6 USD/Mtok，inclusive 下界）。
        let est = p
            .estimate("prov/long", &counts(272_000, 0, 0, 0), at())
            .unwrap();
        assert_eq!(est.cost, dec("1.632"));
        // 999_999 → 仍第一档。
        let est = p
            .estimate("prov/long", &counts(999_999, 0, 0, 0), at())
            .unwrap();
        assert_eq!(est.cost, dec("5.999994"));
        // 1_000_000 → 第二档（8 USD/Mtok）；cache_read 第二档缺价 →
        // token 为 0 时不影响完整性。
        let est = p
            .estimate("prov/long", &counts(1_000_000, 0, 0, 0), at())
            .unwrap();
        assert_eq!(est.cost, dec("8"));
        assert!(est.complete);
        // 第二档带 cache_write token：各档均未提供 cache_write 价（线上
        // 来源）→ T3 按 0 估算，不完整并带估算标志。
        let est = p
            .estimate("prov/long", &counts(1_000_000, 0, 500, 0), at())
            .unwrap();
        assert!(!est.complete, "按 0 估算不冒充完整官方价");
        assert!(est.cache_price_zero_estimated);
        assert_eq!(est.unknown.cache_write, 0);
        let cw = est
            .lines
            .iter()
            .find(|l| l.kind == CostLineKind::CacheWrite)
            .unwrap();
        assert_eq!(cw.rate_kind, RateKind::AssumedZero);
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_pricing_unknown_model() {
        assert!(fixture_pricing().lookup("tencent/hy3:free").is_none());
        assert!(fixture_pricing().lookup("<synthetic>").is_none());
        assert!(
            fixture_pricing()
                .estimate("qwen-x", &counts(1, 1, 0, 0), at())
                .is_none()
        );
    }

    #[test]
    fn test_pricing_missing_component_rules() {
        // T3（2026-11-13）：线上来源缺缓存价按 0 估算（不完整 + 独立披露
        // 标志），与显式 0（完整免费）区分；「缺价 ≠ 免费」的严格未知语义
        // 由外置 pricing.toml / 缺输入价等边界守护（assumed_zero 测试）。
        use crate::modelsdev::{Snapshot, SnapshotEntry};
        let dir = std::env::temp_dir().join(format!("tokenscope-b3-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let snap = dir.join("pricing-modelsdev.json");
        let snapshot = Snapshot {
            v: 2,
            synced_at: "t".into(),
            names: Vec::new(),
            entries: vec![
                // 缺 cache_write/cache_read 键（serde None）
                SnapshotEntry {
                    id: "prov/partial".into(),
                    name: None,
                    canonical_model_id: None,
                    input: Some(dec("1.0")),
                    output: Some(dec("2.0")),
                    cache_read: None,
                    cache_write: None,
                    cache_write_5m: None,
                    cache_write_1h: None,
                    segments: Vec::new(),
                },
                // 显式 0（如旧版 OpenAI 模型无写入计费）
                SnapshotEntry {
                    id: "prov/free-cache".into(),
                    name: None,
                    canonical_model_id: None,
                    input: Some(dec("1.0")),
                    output: Some(dec("2.0")),
                    cache_read: Some(dec("0.0")),
                    cache_write: Some(dec("0.0")),
                    cache_write_5m: None,
                    cache_write_1h: None,
                    segments: Vec::new(),
                },
            ],
        };
        std::fs::write(&snap, serde_json::to_string(&snapshot).unwrap()).unwrap();
        let (p, w) = Pricing::load(None, Some(&snap), None);
        assert!(w.is_empty());

        // T3：缓存价缺失按 0 参与估算（金额只含 input/output），token 不再
        // 进未知；但整体不完整（不冒充完整官方价）并带估算标志。
        let est = p
            .estimate(
                "prov/partial",
                &counts(1_000_000, 1_000_000, 500, 700),
                at(),
            )
            .unwrap();
        assert_eq!(est.cost, dec("3"), "只计已知分项: {est:?}");
        assert!(!est.complete);
        assert!(est.cache_price_zero_estimated);
        assert_eq!(est.unknown.total(), 0);
        let cw = est
            .lines
            .iter()
            .find(|l| l.kind == CostLineKind::CacheWrite)
            .unwrap();
        assert_eq!(cw.rate_kind, RateKind::AssumedZero);

        // 显式零：缓存分项按 0 计价，complete=true（官方免费价）。
        let est = p
            .estimate("prov/free-cache", &counts(1_000_000, 0, 500, 700), at())
            .unwrap();
        assert_eq!(est.cost, dec("1"));
        assert!(est.complete, "显式 0 不是未知: {est:?}");
        assert!(!est.cache_price_zero_estimated);
        assert_eq!(est.unknown.total(), 0);
        std::fs::remove_dir_all(&dir).ok();
    }

    /// 全局 PRICE_CACHE 是共享态，三个索引/缓存测试必须串行。
    static CACHE_TEST_LOCK: std::sync::Mutex<()> = std::sync::Mutex::new(());

    #[test]
    fn test_pricing_warning_survives_cache_hit() {
        // D2：缓存命中也要携带诊断——降级状态随结果持续可见（不变量 11）。
        let dir = std::env::temp_dir().join(format!("tokenscope-d2-warn-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        // 坏外置文件 → 加载警告
        let bad = dir.join("pricing.toml");
        std::fs::write(&bad, "not valid toml [[[").unwrap();
        let idx = dir.join("pricing-index.json");
        let _g = CACHE_TEST_LOCK.lock().unwrap_or_else(|e| e.into_inner());
        let (_, w1, hit1) = Pricing::load_cached(Some(&bad), None, None, &idx);
        assert!(!hit1);
        assert!(!w1.is_empty(), "重建路径应有警告");
        // 进程内缓存命中：警告不丢
        let (_, w2, hit2) = Pricing::load_cached(Some(&bad), None, None, &idx);
        assert!(hit2);
        assert_eq!(w2, w1, "缓存命中的警告必须保持");
        // 模拟重启（清进程缓存）：索引命中，警告随索引持久化
        *PRICE_CACHE.lock().unwrap() = None;
        let (_, w3, hit3) = Pricing::load_cached(Some(&bad), None, None, &idx);
        assert!(hit3, "索引应命中");
        assert_eq!(w3, w1, "索引命中的警告必须保持");
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_pricing_version_invalidates_index() {
        // D2：版本不符的旧索引按失效重建（不因签名相同而命中）。
        let dir = std::env::temp_dir().join(format!("tokenscope-d2-ver-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let idx = dir.join("pricing-index.json");
        let _g = CACHE_TEST_LOCK.lock().unwrap_or_else(|e| e.into_inner());
        *PRICE_CACHE.lock().unwrap() = None;
        let (_, _, _) = Pricing::load_cached(None, None, None, &idx);
        *PRICE_CACHE.lock().unwrap() = None;
        // 篡改版本号为 1（旧格式）
        let mut index: PricingIndex =
            serde_json::from_str(&std::fs::read_to_string(&idx).unwrap()).unwrap();
        index.v = 1;
        std::fs::write(&idx, serde_json::to_string(&index).unwrap()).unwrap();
        let (_, _, hit) = Pricing::load_cached(None, None, None, &idx);
        assert!(!hit, "版本不符必须重建");
        std::fs::remove_dir_all(&dir).ok();
    }

    /// Task 5 fixture：partial 模型（input/output 有价，cache 分项未知）。
    fn partial_pricing_fixture(dir: &std::path::Path) -> Pricing {
        use crate::modelsdev::{Snapshot, SnapshotEntry};
        let snap = dir.join("pricing-modelsdev.json");
        let snapshot = Snapshot {
            v: 2,
            synced_at: "t".into(),
            names: Vec::new(),
            entries: vec![SnapshotEntry {
                id: "prov/partial".into(),
                name: None,
                canonical_model_id: None,
                input: Some(dec("1.0")),
                output: Some(dec("2.0")),
                cache_read: None,
                cache_write: None,
                cache_write_5m: None,
                cache_write_1h: None,
                segments: Vec::new(),
            }],
        };
        std::fs::write(&snap, serde_json::to_string(&snapshot).unwrap()).unwrap();
        let (p, w) = Pricing::load(None, Some(&snap), None);
        assert!(w.is_empty());
        p
    }

    #[test]
    fn test_zero_token_unknown_price_is_complete() {
        // Task 5（P1）：未知分项 token 为 0 时不得标记不完整——
        // 修复前 cw/cr 缺价 + 0 用量也会打 † 。
        let dir = std::env::temp_dir().join(format!("tokenscope-t5-z-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let p = partial_pricing_fixture(&dir);
        let est = p
            .estimate("prov/partial", &counts(1_000_000, 1_000_000, 0, 0), at())
            .unwrap();
        assert!(est.complete, "零 token 的未知分项不影响完整性: {est:?}");
        assert_eq!(est.unknown.total(), 0);
        assert_eq!(est.cost, dec("3"));
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_positive_token_missing_cache_price_is_assumed_zero() {
        let dir = std::env::temp_dir().join(format!("tokenscope-t5-p-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let p = partial_pricing_fixture(&dir);
        let est = p
            .estimate(
                "prov/partial",
                &counts(1_000_000, 1_000_000, 500, 700),
                at(),
            )
            .unwrap();
        // T3：线上缺缓存价按 0 估算——不完整（不冒充完整官方价）、
        // token 不再进未知、金额只含 input/output。
        assert!(!est.complete, "按 0 估算必须标记不完整");
        assert!(est.cache_price_zero_estimated);
        assert_eq!(est.unknown.total(), 0);
        assert_eq!(est.cost, dec("3"), "费用仅含已计价部分");
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_legacy_index_v2_with_builtin_entries_is_invalidated() {
        let _g = CACHE_TEST_LOCK.lock().unwrap_or_else(|e| e.into_inner());
        // Task 3（审阅）：旧索引测试曾用必然不匹配的 stale-sig——重建可能
        // 是签名失配而非版本失效（假阳性）。现改用生产签名函数构造 v2
        // 索引：签名与当前 load_cached 完全一致，仅版本过期，从而证明
        // 重建只由版本检查触发。
        let dir = std::env::temp_dir().join(format!("tokenscope-t5-legacy-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let idx = dir.join("pricing-index.json");
        // 生产同款签名：load_cached(None, None, None, _) 的三源签名。
        let sig = prod_sig_none_sources();
        let legacy = serde_json::json!({
            "v": 2,
            "sig": sig,
            "synced_at": "2026-10-05T00:00:00Z",
            "entries": [
                { "prefix": "legacybuiltinmodel", "display": "legacy-builtin-model",
                  "name": null, "tier": 3, "input": 1.0, "output": 2.0,
                  "cache_write": 0.0, "cache_read": 0.0 }
            ]
        });
        std::fs::write(&idx, serde_json::to_string(&legacy).unwrap()).unwrap();

        // 第一步：证明 fixture 有效——若只有签名检查，旧条目会被命中。
        let restored = load_index(&idx).unwrap().unwrap();
        assert_eq!(restored.sig, sig, "签名必须与生产计算一致");
        let via_from_index = Pricing::from_index(&restored);
        assert!(
            via_from_index.lookup("legacy-builtin-model").is_some(),
            "fixture 有效性：无视版本检查时旧内置条目会被命中"
        );

        // 第二步：当前实现因版本过期重建，旧条目不存在。
        *PRICE_CACHE.lock().unwrap() = None;
        let (p, _, _) = Pricing::load_cached(None, None, None, &idx);
        assert!(
            p.lookup("legacy-builtin-model").is_none(),
            "版本失效必须阻止旧内置条目恢复"
        );
        assert!(p.lookup("claude-sonnet-4-5").is_none(), "无来源 → unknown");
        // 清空进程内缓存，避免污染并行的同签名测试（restart_hit）。
        *PRICE_CACHE.lock().unwrap() = None;
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_pricing_index_migration() {
        // Task 9：旧 v3 扁平索引（首斜杠剥前缀口径）按版本失效重建；
        // 旧快照作纯基础价离线可用；新索引恢复后保留分段；候选计价
        // 不跨来源拼价。
        let dir = std::env::temp_dir().join(format!("tokenscope-t9-mig-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let idx = dir.join("pricing-index.json");
        let _g = CACHE_TEST_LOCK.lock().unwrap_or_else(|e| e.into_inner());
        *PRICE_CACHE.lock().unwrap() = None;
        // 生产同款签名：证明重建只由版本检查触发（v3 < 当前 v4）。
        let sig = prod_sig_none_sources();
        let v3 = serde_json::json!({
            "v": 3,
            "sig": sig,
            "synced_at": "2026-10-06T00:00:00Z",
            "entries": [
                { "prefix": "old-flat-model", "display": "old/flat-model",
                  "name": null, "tier": 1, "input": 1.0, "output": 2.0,
                  "cache_write": 0.0, "cache_read": 0.0 }
            ]
        });
        std::fs::write(&idx, serde_json::to_string(&v3).unwrap()).unwrap();
        let (_, _, hit) = Pricing::load_cached(None, None, None, &idx);
        assert!(!hit, "v3 扁平索引必须按版本失效重建（不猜测渠道键）");
        // 全局 PRICE_CACHE 是共享态：本测试结束前清空，避免污染同签名的
        // 其他密闭性测试（如 restart_hit 的"首次必重建"）。
        *PRICE_CACHE.lock().unwrap() = None;

        // 旧 models.dev v2 快照（无分段字段）→ 离线仅基础价可用。
        use crate::modelsdev::{Snapshot as MdSnap, SnapshotEntry as MdEntry};
        let md_path = dir.join("pricing-modelsdev.json");
        let md_snap = MdSnap {
            v: 2,
            synced_at: "t".into(),
            names: Vec::new(),
            entries: vec![MdEntry {
                canonical_model_id: None,
                id: "prov/legacy".into(),
                name: None,
                input: Some(dec("1.0")),
                output: Some(dec("3.0")),
                cache_read: Some(dec("0.1")),
                cache_write: Some(dec("0.2")),
                cache_write_5m: None,
                cache_write_1h: None,
                segments: Vec::new(),
            }],
        };
        std::fs::write(&md_path, serde_json::to_string(&md_snap).unwrap()).unwrap();
        let (p_legacy, w) = Pricing::load(None, Some(&md_path), None);
        assert!(w.is_empty());
        let est = p_legacy
            .estimate("prov/legacy", &counts(1_000_000, 0, 0, 0), at())
            .unwrap();
        assert_eq!(est.cost, dec("1"), "旧快照按基础价离线计价");
        assert_eq!(est.segment_label, None);

        // 新索引（v4）往返：segments 保留，估算命中高档。
        let mut p_new = Pricing::empty();
        p_new.add_entry(Entry {
            prefix: match_key("prov/seg"),
            display: "prov/seg".into(),
            name: None,
            plan: PricePlan {
                base: PriceRates {
                    cache_write_tiers: None,
                    input: RateSpec::Fixed(dec("2.0")),
                    ..Default::default()
                },
                segments: vec![PriceSegment {
                    label: Some(">100K".into()),
                    min_tokens: 100_001,
                    max_tokens: None,
                    prices: PriceRates {
                        cache_write_tiers: None,
                        input: RateSpec::Fixed(dec("9.0")),
                        ..Default::default()
                    },
                }],
                ..Default::default()
            },
            tier: TIER_MODELSDEV,
        });
        let index = p_new.to_index(sig, "t".into(), Vec::new());
        std::fs::write(&idx, serde_json::to_string(&index).unwrap()).unwrap();
        let restored = Pricing::from_index(&load_index(&idx).unwrap().unwrap());
        let est = restored
            .estimate("prov/seg", &counts(100_001, 0, 0, 0), at())
            .unwrap();
        assert_eq!(
            est.segment_label.as_deref(),
            Some(">100K"),
            "新索引恢复保留分段"
        );
        assert_eq!(est.cost, dec("0.900009"));

        // 来源冲突不跨 provider 拼价：external（贵）与 models.dev（便宜）
        // 同名候选并存，命中行的 source 与四类单价必须同源。
        let ext = dir.join("pricing.toml");
        std::fs::write(
            &ext,
            "[[model]]
prefix = \"prov/seg\"
input = 20.0
output = 40.0
cache_write = 5.0
cache_read = 1.0
",
        )
        .unwrap();
        let (p_mix, wm) = Pricing::load(Some(&ext), Some(&md_path), None);
        assert!(wm.is_empty(), "warnings: {wm:?}");
        let est = p_mix
            .estimate("prov/seg", &counts(1_000_000, 1_000_000, 0, 0), at())
            .unwrap();
        let m = est.matched.as_ref().unwrap();
        assert_eq!(m.source, "external", "贵候选胜出");
        let ext_in = est
            .lines
            .iter()
            .find(|l| l.kind == CostLineKind::Input)
            .unwrap();
        assert_eq!(
            ext_in.unit_price,
            Some(dec("20.0")),
            "input 单价来自 external"
        );
        let ext_out = est
            .lines
            .iter()
            .find(|l| l.kind == CostLineKind::Output)
            .unwrap();
        assert_eq!(
            ext_out.unit_price,
            Some(dec("40.0")),
            "output 单价同源，不从 models.dev 拼价"
        );
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_pricing_index_restart_hit() {
        // D2/F10 接线：索引文件签名一致 → 跳过双快照解析直接恢复。
        let dir = std::env::temp_dir().join(format!("tokenscope-b3-idx-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let idx = dir.join("pricing-index.json");
        let _g = CACHE_TEST_LOCK.lock().unwrap_or_else(|e| e.into_inner());
        let (p1, _, hit1) = Pricing::load_cached(None, None, None, &idx);
        assert!(!hit1, "首次必重建");
        // 清空进程内缓存，模拟重启：签名一致 → 索引命中。
        *PRICE_CACHE.lock().unwrap() = None;
        let (p2, w2, hit2) = Pricing::load_cached(None, None, None, &idx);
        assert!(hit2, "索引文件应命中");
        assert!(w2.is_empty());
        assert_eq!(p2.all_entries().count(), p1.all_entries().count());
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_pricing_cost_math() {
        let est = fixture_pricing()
            .estimate(
                "claude-sonnet-4-5",
                &counts(1_000_000, 1_000_000, 0, 0),
                at(),
            )
            .unwrap();
        assert_eq!(est.cost, dec("18"));
        assert!(est.complete);
        let est = fixture_pricing()
            .estimate(
                "claude-sonnet-4-5",
                &counts(0, 0, 1_000_000, 1_000_000),
                at(),
            )
            .unwrap();
        assert_eq!(est.cost, dec("4.05"));
        let est = fixture_pricing()
            .estimate("gpt-5.6-sol", &counts(800, 100, 50, 200), at())
            .unwrap();
        // 纯价格数学：桶值直接给定（不经适配器）。
        // Task 4 校正后：800*4 + 100*20 + 50*5.0(写) + 200*0.4(读)。
        assert_eq!(est.cost, dec("0.00553"));
    }

    #[test]
    fn test_pricing_entries_segments() {
        // Task 8：设置页条目携带原始键/渠道/来源/依据/分段/峰谷视图；
        // 缺失分项 = None（前端显示"未知"），显式 0 保留为 0。
        let mut p = Pricing::empty();
        // 分段条目：基础价缺 cache_read（None），显式 0 的 cache_write。
        p.add_entry(Entry {
            prefix: match_key("nano-gpt/qwen/tiered-view"),
            display: "nano-gpt/qwen/tiered-view".into(),
            name: Some("Tiered View".into()),
            plan: PricePlan {
                basis: Some(PricingBasis::PromptTokens),
                application: Some(PricingApplication::WholeRequest),
                base: PriceRates {
                    cache_write_tiers: None,
                    input: RateSpec::Fixed(dec("4.0")),
                    output: RateSpec::Fixed(dec("20.0")),
                    cache_write: RateSpec::Fixed(dec("0.0")),
                    cache_read: RateSpec::Unknown,
                },
                segments: vec![PriceSegment {
                    label: Some(">272K".into()),
                    min_tokens: 272_001,
                    max_tokens: None,
                    prices: PriceRates {
                        cache_write_tiers: None,
                        input: RateSpec::Fixed(dec("8.0")),
                        ..Default::default()
                    },
                }],
                schedules: vec![PriceSchedule {
                    label: Some("peak".into()),
                    timezone: Some("UTC".into()),
                    periods: vec![SchedulePeriod {
                        label: None,
                        start_time: "12:00".into(),
                        end_time: "14:00".into(),
                        weekdays: Some(vec!["mon".into(), "fri".into()]),
                        prices: PriceRates {
                            cache_write_tiers: None,
                            input: RateSpec::Fixed(dec("30.0")),
                            ..Default::default()
                        },
                    }],
                    ..Default::default()
                }],
            },
            tier: TIER_EXTERNAL,
        });
        // 普通条目：无分段无时间规则。
        p.add_entry(Entry {
            prefix: match_key("plain-model"),
            display: "plain-model".into(),
            name: None,
            plan: PricePlan {
                base: PriceRates {
                    cache_write_tiers: None,
                    input: RateSpec::Fixed(dec("1.0")),
                    output: RateSpec::Fixed(dec("2.0")),
                    cache_write: RateSpec::Fixed(dec("0.25")),
                    cache_read: RateSpec::Fixed(dec("0.02")),
                },
                ..Default::default()
            },
            tier: TIER_MODELSDEV,
        });
        let entries = p.entries();
        let t = entries
            .iter()
            .find(|e| e.prefix == "nano-gpt/qwen/tiered-view")
            .unwrap();
        assert_eq!(t.source, "外置");
        assert_eq!(t.channel.as_deref(), Some("nano-gpt"));
        assert_eq!(t.name.as_deref(), Some("Tiered View"));
        assert_eq!(t.basis, Some(PricingBasis::PromptTokens));
        assert!(t.has_tiered_pricing);
        assert_eq!(t.segments.len(), 1);
        assert_eq!(
            (t.segments[0].min_tokens, t.segments[0].max_tokens),
            (272_001, None)
        );
        assert_eq!(t.segments[0].label.as_deref(), Some(">272K"));
        assert_eq!(t.segments[0].prices.input, Some(dec("8.0")));
        assert_eq!(t.schedules.len(), 1);
        let period = &t.schedules[0].periods[0];
        assert_eq!(
            (period.start_time.as_str(), period.end_time.as_str()),
            ("12:00", "14:00")
        );
        assert_eq!(
            period.weekdays.as_ref().map(|w| w.len()),
            Some(2),
            "星期限制随规则透出"
        );
        // 基础价视图：显式 0 保留为 Fixed(0)、缺失 = Unknown（不折叠成 0）。
        assert_eq!(t.cache_write, RateSpec::Fixed(dec("0.0")));
        assert_eq!(t.cache_read, RateSpec::Unknown);
        assert!(t.base_incomplete);
        // 普通条目：保持现有布局语义（无分段/时间规则、四价齐全）。
        let pl = entries.iter().find(|e| e.prefix == "plain-model").unwrap();
        assert!(!pl.has_tiered_pricing);
        assert!(pl.segments.is_empty() && pl.schedules.is_empty());
        assert_eq!(pl.channel, None);
        assert_eq!(
            (&pl.input, &pl.cache_read),
            (&RateSpec::Fixed(dec("1.0")), &RateSpec::Fixed(dec("0.02")))
        );
        // 序列化：segments/schedules 可见，未知分项为 null。
        let json = serde_json::to_string(&t).unwrap();
        assert!(json.contains("\"min_tokens\":272001"));
        assert!(json.contains("\"cache_read\":null"));
        assert!(json.contains("\"cache_write\":\"0\""));
        let json_pl = serde_json::to_string(&pl).unwrap();
        assert!(!json_pl.contains("segments"), "无分段条目跳过分段字段");
    }

    #[test]
    fn test_pricing_cost_breakdown() {
        // Task 5：统一估算器输出请求级 breakdown——四行明细与总价同源；
        // 阈值边界、部分缺价、峰谷与分段条件切换、重复估算确定性。
        let rates = |i: Decimal, o: Decimal, cw: Decimal, cr: Decimal| PriceRates {
            cache_write_tiers: None,
            input: RateSpec::Fixed(i),
            output: RateSpec::Fixed(o),
            cache_write: RateSpec::Fixed(cw),
            cache_read: RateSpec::Fixed(cr),
        };
        let mut p = Pricing::empty();
        // 渠道 fixed：固定四价，无分段无时间规则。
        p.add_entry(Entry {
            prefix: match_key("chan-fixed/bd"),
            display: "chan-fixed/bd".into(),
            name: None,
            plan: PricePlan {
                base: rates(dec("8"), dec("4"), dec("1"), dec("0.5")),
                ..Default::default()
            },
            tier: TIER_OPENROUTER,
        });
        // 渠道 tiered：基础 2/1/0.5/缺 + >272001 段（只覆盖 input/output，
        // cache 回退基础，cache_read 全程缺价）。
        p.add_entry(Entry {
            prefix: match_key("chan-tiered/bd"),
            display: "chan-tiered/bd".into(),
            name: None,
            plan: PricePlan {
                basis: Some(PricingBasis::PromptTokens),
                base: PriceRates {
                    cache_write_tiers: None,
                    input: RateSpec::Fixed(dec("2.0")),
                    output: RateSpec::Fixed(dec("1.0")),
                    cache_write: RateSpec::Fixed(dec("0.5")),
                    cache_read: RateSpec::Unknown,
                },
                segments: vec![PriceSegment {
                    label: Some(">272K".into()),
                    min_tokens: 272_001,
                    max_tokens: None,
                    prices: PriceRates {
                        cache_write_tiers: None,
                        input: RateSpec::Fixed(dec("10.0")),
                        output: RateSpec::Fixed(dec("5.0")),
                        cache_write: RateSpec::Unknown,
                        cache_read: RateSpec::Unknown,
                    },
                }],
                ..Default::default()
            },
            tier: TIER_OPENROUTER,
        });
        // 渠道 peak：基础 1/2/缺/缺 + 工作日 12:00-14:00 UTC 峰时 input 30。
        p.add_entry(Entry {
            prefix: match_key("chan-peak/bd"),
            display: "chan-peak/bd".into(),
            name: None,
            plan: PricePlan {
                base: PriceRates {
                    cache_write_tiers: None,
                    input: RateSpec::Fixed(dec("1.0")),
                    output: RateSpec::Fixed(dec("2.0")),
                    cache_write: RateSpec::Unknown,
                    cache_read: RateSpec::Unknown,
                },
                schedules: vec![PriceSchedule {
                    label: Some("peak".into()),
                    timezone: Some("UTC".into()),
                    periods: vec![SchedulePeriod {
                        label: None,
                        start_time: "12:00".into(),
                        end_time: "14:00".into(),
                        weekdays: Some(
                            ["mon", "tue", "wed", "thu", "fri"]
                                .iter()
                                .map(|s| s.to_string())
                                .collect(),
                        ),
                        prices: PriceRates {
                            cache_write_tiers: None,
                            input: RateSpec::Fixed(dec("30.0")),
                            ..Default::default()
                        },
                    }],
                    ..Default::default()
                }],
                ..Default::default()
            },
            tier: TIER_OPENROUTER,
        });
        fn line_of(est: &CostEstimate, kind: CostLineKind) -> &CostLine {
            est.lines.iter().find(|l| l.kind == kind).unwrap()
        }
        let monday = "2026-01-05"; // 周一
        let noon: jiff::Timestamp = format!("{monday}T13:00:00Z").parse().unwrap();
        let afternoon: jiff::Timestamp = format!("{monday}T15:00:00Z").parse().unwrap();

        // 场景 1（两阶段语义，缓存读取定价解析计划 Task 4）：峰时 + 低于阈值。
        // 候选总价 fixed=1.02（完整）、tiered=0.255（cache_read 缺）、
        // peak=3.1（cache 两项缺）——旧语义 peak 胜出（缺价按 0 比较），
        // 新语义**完整候选优先**：fixed 胜出，不完整的 peak/tiered 被排除
        // 并给结构化提示（它们补价后可能更高，结果不是严格上界）。
        let tc = counts(100_000, 50_000, 10_000, 20_000);
        let est = p.estimate("chan-fixed/bd", &tc, noon).unwrap();
        assert_eq!(est.matched.as_ref().unwrap().raw_key, "chan-fixed/bd");
        assert_eq!(est.cost, dec("1.02"));
        assert!(est.complete, "完整候选胜出 → 全部计价");
        assert_eq!(est.unknown, TokenCounts::default());
        assert_eq!(
            est.matched.as_ref().unwrap().reason,
            "highest_complete_cost"
        );
        let m = est.matched.as_ref().unwrap();
        assert_eq!(m.complete_candidate_count, 1);
        assert_eq!(m.incomplete_candidate_count, 2);
        assert_eq!(m.incomplete_candidates_excluded, 2);
        let warn = est.excluded_candidate_warning.as_deref().unwrap();
        assert!(warn.contains("2 个候选") && warn.contains("chan-peak/bd"));
        // 四行明细：fixed 基础价全计价。
        let li = line_of(&est, CostLineKind::Input);
        assert_eq!(
            (li.tokens, li.unit_price.clone()),
            (100_000, Some(dec("8.0")))
        );
        assert_eq!(li.subtotal, dec("0.8"));
        assert_eq!(est.lines.len(), 4);

        // 场景 1b：只有不完整候选时回退部分候选最高（peak 3.1 > tiered）。
        let est_partial = {
            let mut p3 = Pricing::empty();
            p3.add_entry(Entry {
                prefix: match_key("chan-peak/bd"),
                display: "chan-peak/bd".into(),
                name: None,
                plan: PricePlan {
                    base: PriceRates {
                        cache_write_tiers: None,
                        input: RateSpec::Fixed(dec("1.0")),
                        output: RateSpec::Fixed(dec("2.0")),
                        cache_write: RateSpec::Unknown,
                        cache_read: RateSpec::Unknown,
                    },
                    schedules: vec![PriceSchedule {
                        label: Some("peak".into()),
                        timezone: Some("UTC".into()),
                        periods: vec![SchedulePeriod {
                            label: None,
                            start_time: "12:00".into(),
                            end_time: "14:00".into(),
                            weekdays: Some(
                                ["mon", "tue", "wed", "thu", "fri"]
                                    .iter()
                                    .map(|s| s.to_string())
                                    .collect(),
                            ),
                            prices: PriceRates {
                                cache_write_tiers: None,
                                input: RateSpec::Fixed(dec("30.0")),
                                ..Default::default()
                            },
                        }],
                        ..Default::default()
                    }],
                    ..Default::default()
                },
                tier: TIER_OPENROUTER,
            });
            p3.estimate("chan-peak/bd", &tc, noon).unwrap()
        };
        assert_eq!(
            est_partial.matched.as_ref().unwrap().reason,
            "highest_partial_cost"
        );
        assert!(!est_partial.complete);
        // T3：线上缺缓存价按 0 估算——token 不再进未知，但整体不完整。
        assert!(est_partial.cache_price_zero_estimated);
        assert_eq!(est_partial.unknown.total(), 0);
        assert_eq!(est_partial.basis_value, 130_000, "basis = input+cw+cr");
        assert_eq!(
            est_partial
                .matched
                .as_ref()
                .unwrap()
                .schedule_label
                .as_deref(),
            Some("peak")
        );
        // 四行明细：input 峰价 30、output 规则回退基础 2、缓存两项按 0 估算。
        let li = line_of(&est_partial, CostLineKind::Input);
        assert_eq!(
            (li.tokens, li.unit_price.clone()),
            (100_000, Some(dec("30.0")))
        );
        assert_eq!(li.subtotal, dec("3"));
        let lo = line_of(&est_partial, CostLineKind::Output);
        assert_eq!(
            (lo.tokens, lo.unit_price.clone()),
            (50_000, Some(dec("2.0")))
        );
        assert_eq!(lo.subtotal, dec("0.1"));
        for kind in [CostLineKind::CacheWrite, CostLineKind::CacheRead] {
            let l = line_of(&est_partial, kind);
            assert!(l.priced && l.unit_price == Some(dec("0.0")) && l.subtotal.is_zero());
            assert_eq!(l.rate_kind, RateKind::AssumedZero);
        }
        assert_eq!(est_partial.lines.len(), 4);
        assert!(est_partial.excluded_candidate_warning.is_none());

        // 场景 2：非峰时同请求 → fixed 1.02 完整计价胜出。
        let est = p.estimate("chan-fixed/bd", &tc, afternoon).unwrap();
        assert_eq!(est.matched.as_ref().unwrap().raw_key, "chan-fixed/bd");
        assert!(est.complete);
        assert_eq!(est.unknown, TokenCounts::default());
        let li = line_of(&est, CostLineKind::Input);
        assert_eq!(
            (li.tokens, li.unit_price.clone()),
            (100_000, Some(dec("8.0")))
        );
        let lcr = line_of(&est, CostLineKind::CacheRead);
        assert_eq!(
            (lcr.tokens, lcr.unit_price.clone(), lcr.priced),
            (20_000, Some(dec("0.5")), true)
        );
        assert_eq!(lcr.subtotal, dec("0.01"));

        // 场景 3：恰好超过阈值 272001 → tiered 高档（input 10/output 5，
        // cache_write 回退 0.5，cache_read 缺价）胜过 fixed 的高价。
        let tc_hi = counts(272_001, 1_000, 0, 0);
        let est = p.estimate("chan-fixed/bd", &tc_hi, afternoon).unwrap();
        // fixed = 272001*8 + 1000*4 = 2.180008；tiered = 272001*10 + 1000*5 = 2.72501。
        assert_eq!(est.matched.as_ref().unwrap().raw_key, "chan-tiered/bd");
        assert_eq!(est.segment_label.as_deref(), Some(">272K"));
        assert_eq!(est.cost, dec("2.72501"));
        assert_eq!(est.basis_value, 272_001);
        let li = line_of(&est, CostLineKind::Input);
        assert_eq!(li.unit_price, Some(dec("10.0")));
        // 低于阈值 272000 → tiered 基础价 2 便宜不过 fixed 8 → fixed 胜。
        let tc_edge = counts(272_000, 1_000, 0, 0);
        let est = p.estimate("chan-fixed/bd", &tc_edge, afternoon).unwrap();
        assert_eq!(est.matched.as_ref().unwrap().raw_key, "chan-fixed/bd");
        assert_eq!(est.segment_label, None);

        // 场景 4：分段只覆盖部分价格字段——tiered 命中高档时 cache_write
        // 回退基础 0.5 而非 0/未知。
        let tc_cw = counts(272_001, 0, 1_000, 0);
        let est = p.estimate("chan-tiered/bd", &tc_cw, afternoon).unwrap();
        let l = line_of(&est, CostLineKind::CacheWrite);
        assert_eq!(
            (l.unit_price.clone(), l.priced),
            (Some(dec("0.5")), true),
            "分段缺 cache → 回退基础价"
        );

        // 场景 5：完全缺价候选（无基础无分段命中）——所有 token 进 unknown。
        let mut p2 = Pricing::empty();
        p2.add_entry(Entry {
            prefix: match_key("chan-none/bd"),
            display: "chan-none/bd".into(),
            name: None,
            plan: PricePlan::default(),
            tier: TIER_OPENROUTER,
        });
        let est = p2
            .estimate("chan-none/bd", &counts(1_000, 2_000, 0, 0), afternoon)
            .unwrap();
        assert_eq!(est.cost, dec("0.0"));
        assert!(!est.complete);
        assert_eq!(est.unknown.input, 1_000);
        assert_eq!(est.unknown.output, 2_000);
        assert!(est.lines.iter().all(|l| !l.priced));

        // 场景 6：同一请求估算两次 → breakdown 与总价完全相同（纯函数）。
        let a = p.estimate("chan-fixed/bd", &tc, noon).unwrap();
        let b = p.estimate("chan-fixed/bd", &tc, noon).unwrap();
        assert_eq!(a, b);
        // breakdown 行可序列化（Task 6/7 的 DTO 载体）。
        let json = serde_json::to_string(&a.lines).unwrap();
        assert!(json.contains("\"kind\":\"input\""));
        assert!(json.contains("\"priced\":true"));
    }

    #[test]
    fn test_pricing_time_condition_candidate() {
        // Task 4A：峰谷时间规则参与候选最高费用裁决；历史事件按事件时间
        // 与规则时区换算，绝不读当前墙上时钟。
        let mut p = Pricing::empty();
        // 渠道 A：无时间规则，固定 input 8.0。
        p.add_entry(Entry {
            prefix: match_key("chan-a/timed"),
            display: "chan-a/timed".into(),
            name: None,
            plan: PricePlan {
                base: PriceRates {
                    cache_write_tiers: None,
                    input: RateSpec::Fixed(dec("8.0")),
                    ..Default::default()
                },
                ..Default::default()
            },
            tier: TIER_OPENROUTER,
        });
        // 渠道 B：UTC 峰时窗 08:00-20:00（工作日）input 20.0；规则级基线 2.0。
        p.add_entry(Entry {
            prefix: match_key("chan-b/timed"),
            display: "chan-b/timed".into(),
            name: None,
            plan: PricePlan {
                base: PriceRates::default(),
                schedules: vec![PriceSchedule {
                    label: Some("peak".into()),
                    timezone: Some("UTC".into()),
                    periods: vec![SchedulePeriod {
                        label: None,
                        start_time: "08:00".into(),
                        end_time: "20:00".into(),
                        weekdays: Some(
                            ["mon", "tue", "wed", "thu", "fri"]
                                .iter()
                                .map(|s| s.to_string())
                                .collect(),
                        ),
                        prices: PriceRates {
                            cache_write_tiers: None,
                            input: RateSpec::Fixed(dec("20.0")),
                            ..Default::default()
                        },
                    }],
                    prices: PriceRates {
                        cache_write_tiers: None,
                        input: RateSpec::Fixed(dec("2.0")),
                        ..Default::default()
                    },
                    ..Default::default()
                }],
                ..Default::default()
            },
            tier: TIER_OPENROUTER,
        });
        let counts1m = counts(1_000_000, 0, 0, 0);
        // 2026-01-05 是周一：12:00 UTC 在峰时窗内 → B 20.0 > A 8.0 → B。
        let monday_noon: jiff::Timestamp = "2026-01-05T12:00:00Z".parse().unwrap();
        let est = p.estimate("chan-a/timed", &counts1m, monday_noon).unwrap();
        assert_eq!(est.matched.as_ref().unwrap().raw_key, "chan-b/timed");
        assert_eq!(est.cost, dec("20"));
        let m = est.matched.as_ref().unwrap();
        assert_eq!(m.schedule_label.as_deref(), Some("peak"));
        assert_eq!(m.schedule_timezone.as_deref(), Some("UTC"));
        assert_eq!(m.request_at.as_deref(), Some("2026-01-05T12:00:00Z"));
        // 同日 23:00 UTC（非高峰）→ B 规则级基线 2.0 < A 8.0 → A。
        let monday_night: jiff::Timestamp = "2026-01-05T23:00:00Z".parse().unwrap();
        let est = p.estimate("chan-a/timed", &counts1m, monday_night).unwrap();
        assert_eq!(est.matched.as_ref().unwrap().raw_key, "chan-a/timed");
        assert_eq!(est.cost, dec("8"));
        // 周六（2026-01-10）12:00 UTC：峰时窗有星期限制 → 不命中 → B 2.0 → A。
        let saturday: jiff::Timestamp = "2026-01-10T12:00:00Z".parse().unwrap();
        let est = p.estimate("chan-a/timed", &counts1m, saturday).unwrap();
        assert_eq!(est.matched.as_ref().unwrap().raw_key, "chan-a/timed");

        // 声明时区生效：Asia/Shanghai（UTC+8）本地峰时窗 = UTC 00:00-12:00。
        let mut p2 = Pricing::empty();
        for (raw, sched) in [
            (
                "chan-c/tz",
                Some(PriceSchedule {
                    label: Some("peak".into()),
                    timezone: Some("Asia/Shanghai".into()),
                    periods: vec![SchedulePeriod {
                        label: None,
                        start_time: "08:00".into(),
                        end_time: "20:00".into(),
                        weekdays: None,
                        prices: PriceRates {
                            cache_write_tiers: None,
                            input: RateSpec::Fixed(dec("30.0")),
                            ..Default::default()
                        },
                    }],
                    prices: PriceRates {
                        cache_write_tiers: None,
                        input: RateSpec::Fixed(dec("1.0")),
                        ..Default::default()
                    },
                    ..Default::default()
                }),
            ),
            ("chan-d/tz", None),
        ] {
            p2.add_entry(Entry {
                prefix: match_key(raw),
                display: raw.to_string(),
                name: None,
                plan: PricePlan {
                    base: PriceRates {
                        cache_write_tiers: None,
                        input: RateSpec::Fixed(dec("9.0")),
                        ..Default::default()
                    },
                    schedules: sched.into_iter().collect(),
                    ..Default::default()
                },
                tier: TIER_OPENROUTER,
            });
        }
        // 周一 04:00 UTC = 上海 12:00 → 峰时 30.0 > 9.0 → C。
        let est = p2
            .estimate(
                "chan-c/tz",
                &counts1m,
                "2026-01-05T04:00:00Z".parse().unwrap(),
            )
            .unwrap();
        assert_eq!(est.matched.as_ref().unwrap().raw_key, "chan-c/tz");
        assert_eq!(est.cost, dec("30"));
        // 周一 20:00 UTC = 上海周二 04:00（窗外）→ 规则级 1.0 < 9.0 → D。
        let est = p2
            .estimate(
                "chan-c/tz",
                &counts1m,
                "2026-01-05T20:00:00Z".parse().unwrap(),
            )
            .unwrap();
        assert_eq!(est.matched.as_ref().unwrap().raw_key, "chan-d/tz");
        assert_eq!(est.cost, dec("9"));

        // 同渠道重叠窗口：按当前条件取更贵的完整规则（不逐项拼价）。
        let mut p3 = Pricing::empty();
        p3.add_entry(Entry {
            prefix: match_key("chan-e/ov"),
            display: "chan-e/ov".into(),
            name: None,
            plan: PricePlan {
                base: PriceRates::default(),
                schedules: vec![PriceSchedule {
                    label: Some("double".into()),
                    timezone: Some("UTC".into()),
                    periods: vec![
                        SchedulePeriod {
                            label: None,
                            start_time: "08:00".into(),
                            end_time: "20:00".into(),
                            weekdays: None,
                            prices: PriceRates {
                                cache_write_tiers: None,
                                input: RateSpec::Fixed(dec("5.0")),
                                ..Default::default()
                            },
                        },
                        SchedulePeriod {
                            label: None,
                            start_time: "10:00".into(),
                            end_time: "18:00".into(),
                            weekdays: None,
                            prices: PriceRates {
                                cache_write_tiers: None,
                                input: RateSpec::Fixed(dec("12.0")),
                                ..Default::default()
                            },
                        },
                    ],
                    prices: PriceRates::default(),
                    ..Default::default()
                }],
                ..Default::default()
            },
            tier: TIER_OPENROUTER,
        });
        // 12:00 两窗同时命中 → 取更贵规则 12.0。
        let est = p3.estimate("chan-e/ov", &counts1m, monday_noon).unwrap();
        assert_eq!(est.cost, dec("12"));
        assert_eq!(
            est.matched.as_ref().unwrap().schedule_label.as_deref(),
            Some("double")
        );
        // 09:00 只命中第一窗 → 5.0。
        let est = p3
            .estimate(
                "chan-e/ov",
                &counts1m,
                "2026-01-05T09:00:00Z".parse().unwrap(),
            )
            .unwrap();
        assert_eq!(est.cost, dec("5"));
    }

    #[test]
    fn test_pricing_external_segment() {
        // Task 4：外置 TOML 分段语法。合法条目带分段生效；非法 basis、负价、
        // 重叠区间、空洞（未封尾）与未支持的时间规则各自给出诊断且不影响
        // 同文件其他条目。
        let dir = std::env::temp_dir().join(format!("tokenscope-ext-seg-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        let path = write(
            &dir,
            "pricing.toml",
            r#"
[[model]]
prefix = "gpt-5.6"
basis = "prompt_tokens"
application = "whole_request"
input = 4.0
output = 20.0
cache_write = 5.0
cache_read = 0.4

[[model.segment]]
label = ">272K"
min_tokens = 272001
input = 8.0
output = 30.0
cache_write = 10.0
cache_read = 0.8

[[model]]
prefix = "bad-basis"
basis = "audio_seconds"
input = 1.0
output = 1.0
cache_write = 0.0
cache_read = 0.0

[[model]]
prefix = "neg-price"
input = -1.0
output = 1.0
cache_write = 0.0
cache_read = 0.0

[[model]]
prefix = "overlap-seg"
input = 1.0
output = 1.0
cache_write = 0.0
cache_read = 0.0

[[model.segment]]
min_tokens = 100000
max_tokens = 200000
input = 2.0
output = 2.0
cache_write = 0.0
cache_read = 0.0

[[model.segment]]
min_tokens = 150000
input = 3.0
output = 3.0
cache_write = 0.0
cache_read = 0.0

[[model]]
prefix = "gap-seg"
input = 1.0
output = 1.0
cache_write = 0.0
cache_read = 0.0

[[model.segment]]
min_tokens = 100000
max_tokens = 200000
input = 2.0
output = 2.0
cache_write = 0.0
cache_read = 0.0

[[model.segment]]
min_tokens = 300000
input = 3.0
output = 3.0
cache_write = 0.0
cache_read = 0.0

[[model]]
prefix = "with-schedule"
input = 1.0
output = 1.0
cache_write = 0.0
cache_read = 0.0

[[model.schedule]]
timezone = "Mars/Olympus"

[[model.schedule.period]]
start_time = "00:00"
end_time = "08:00"
input = 0.5
output = 0.5
cache_write = 0.0
cache_read = 0.0
"#,
        );
        let (p, warnings) = Pricing::load(Some(&path), None, None);
        assert_eq!(warnings.len(), 5, "warnings: {warnings:?}");
        assert!(warnings.iter().any(|w| w.contains("bad-basis")));
        assert!(warnings.iter().any(|w| w.contains("neg-price")));
        assert!(warnings.iter().any(|w| w.contains("overlap-seg")));
        assert!(warnings.iter().any(|w| w.contains("gap-seg")));
        assert!(warnings.iter().any(|w| w.contains("with-schedule")));
        // 非法条目不得静默生效；时间规则非法只跳过规则，条目仍按基础价生效。
        assert!(p.lookup("bad-basis").is_none());
        assert!(p.lookup("neg-price").is_none());
        assert!(p.lookup("overlap-seg").is_none());
        assert!(p.lookup("gap-seg").is_none());
        let est = p
            .estimate("with-schedule", &counts(1_000, 0, 0, 0), at())
            .unwrap();
        assert!(est.complete, "时间规则被跳过 → 按基础价完整计价");
        assert_eq!(est.cost, dec("0.001"));
        // 合法条目带分段生效：272000 基础档、272001 高档。
        let est = p
            .estimate("gpt-5.6", &counts(272_000, 0, 0, 0), at())
            .unwrap();
        assert_eq!(est.cost, dec("1.088"));
        let est = p
            .estimate("gpt-5.6", &counts(272_001, 0, 0, 0), at())
            .unwrap();
        assert_eq!(est.cost, dec("2.176008"));
        let m = est.matched.as_ref().unwrap();
        assert_eq!(m.source, "external");
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_pricing_external_missing_is_silent() {
        let (p, warnings) = Pricing::load(Some(Path::new("Z:/no-such/pricing.toml")), None, None);
        assert_eq!(p.external_count(), 0);
        assert!(warnings.is_empty());
    }

    #[test]
    fn test_pricing_external_override_and_append() {
        let dir = std::env::temp_dir().join(format!("tokenscope-m5-ext-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        let path = write(
            &dir,
            "pricing.toml",
            r#"
[[model]]
prefix = "claude-opus-5"
input = 9.0
output = 9.0
cache_write = 9.0
cache_read = 9.0

[[model]]
prefix = "my-model/zen"
input = 1.0
output = 2.0
cache_write = 0.0
cache_read = 0.0
"#,
        );
        let (p, warnings) = Pricing::load(Some(&path), None, None);
        assert!(warnings.is_empty());
        assert_eq!(p.external_count(), 2);
        assert_eq!(
            p.lookup("claude-opus-5").unwrap().plan.base.input,
            Some(dec("9.0"))
        );
        assert_eq!(
            p.lookup("my-model/zen-2").unwrap().plan.base.output,
            Some(dec("2.0"))
        );
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_pricing_external_broken_no_fallback() {
        let dir = std::env::temp_dir().join(format!("tokenscope-m5-extbad-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        let path = write(&dir, "pricing.toml", "not valid toml [[[");
        let (p, warnings) = Pricing::load(Some(&path), None, None);
        assert_eq!(p.external_count(), 0);
        assert!(
            p.lookup("claude-opus-5").is_none(),
            "坏外置后无任何兜底来源 → 未知"
        );
        assert_eq!(warnings.len(), 1);
        assert!(warnings[0].contains("解析失败"));
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_pricing_tier_order() {
        // 三层候选并存（外置 > OpenRouter > models.dev）。lookup 按
        // tie-break（来源优先级）取层级高者；estimate 按本次请求费用取
        // 最高者——此处外置 42 > openrouter 3，两种口径都选外置。
        let dir = std::env::temp_dir().join(format!("tokenscope-m5-tier-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        let external = write(
            &dir,
            "pricing.toml",
            // 外置与 openrouter 同前缀（claude-sonnet-4-5）：层级优先，外置 42 胜出
            "[[model]]\nprefix = \"claude-sonnet-4-5\"\ninput = 42.0\noutput = 42.0\ncache_write = 0.0\ncache_read = 0.0\n",
        );
        let snapshot = write(
            &dir,
            "pricing-openrouter.json",
            r#"{"synced_at":"t","entries":[
                {"id":"anthropic/claude-sonnet-4.5","name":"Claude Sonnet 4.5",
                 "prompt":0.000003,"completion":0.000015,
                 "cache_read":0.0000003,"cache_write":0.00000375},
                {"id":"openai/gpt-5.2","name":"GPT-5.2",
                 "prompt":0.000007,"completion":0.00005,"cache_read":0,"cache_write":0},
                {"id":"tencent/hy3:free","name":"HY3 free",
                 "prompt":0,"completion":0,"cache_read":0,"cache_write":0}
            ]}"#,
        );
        let (p, warnings) = Pricing::load(Some(&external), None, Some(&snapshot));
        assert!(warnings.is_empty(), "warnings: {warnings:?}");

        // 外置层压过 openrouter（同前缀，层级优先）
        let hit = p.lookup("claude-sonnet-4-5-20250929").unwrap();
        assert_eq!(hit.plan.base.input, Some(dec("42.0")));
        // openrouter 层生效：点号命名归一化命中（无内置兜底，独立计价）
        assert_eq!(
            p.lookup("gpt-5.2-20260101").unwrap().plan.base.input,
            Some(dec("7.0"))
        );
        // Task 1：外置/openrouter 都没有的模型 → unknown（无编译期兜底）
        assert!(p.lookup("claude-sonnet-4").is_none());
        // 免费变体经最长前缀命中 :free 条目 → 0 价（known，非 unknown）
        let free = p.lookup("tencent/hy3:free").unwrap();
        assert_eq!(free.plan.base.input, Some(dec("0.0")));
        // 条目来源标识与显示名
        let entries = p.entries();

        assert!(
            entries
                .iter()
                .any(|e| e.source == "OpenRouter" && e.name.as_deref() == Some("Claude Sonnet 4.5"))
        );
        // 悬浮对照：外置行的同前缀 openrouter 对照价仍然挂接
        let sonnet_ext = entries
            .iter()
            .find(|e| e.source == "外置" && e.prefix == "claude-sonnet-4-5")
            .expect("外置 sonnet-4-5 行应存在");
        let or = sonnet_ext
            .openrouter
            .as_ref()
            .expect("同前缀 openrouter 条目应挂上对照价");
        assert_eq!(or.input, RateSpec::Fixed(dec("3.0")));
        assert_eq!(or.name.as_deref(), Some("Claude Sonnet 4.5"));
        // Task 1：不再有"内置"来源行
        assert!(entries.iter().all(|e| e.source != "内置"));
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_pricing_variant_isolation() {
        // Task 2A：变体条目只在 variant 完全一致时精确命中；查询 variant
        // 无同变体条目时回退到基名价格，但匹配方式必须显式标记 fallback。
        // `:free` 条目永远不得在回退段命中其他变体（回退只对无 variant 条目）。
        let dir = std::env::temp_dir().join(format!("tokenscope-m5-var-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        let snapshot = write(
            &dir,
            "pricing-openrouter.json",
            r#"{"synced_at":"t","entries":[
                {"id":"tencent/hy3","name":"HY3",
                 "prompt":0.0000000825,"completion":0.0000004,"cache_read":0,"cache_write":0},
                {"id":"tencent/hy3:free","name":"HY3 free",
                 "prompt":0,"completion":0,"cache_read":0,"cache_write":0}
            ]}"#,
        );
        let (p, warnings) = Pricing::load(None, None, Some(&snapshot));
        assert!(warnings.is_empty());
        // 精确变体命中 0 价
        assert_eq!(
            p.lookup("tencent/hy3:free").unwrap().plan.base.input,
            Some(dec("0.0"))
        );
        // 基名命中基名价格
        assert_eq!(
            p.lookup("tencent/hy3")
                .unwrap()
                .plan
                .base
                .input
                .resolve_direct(),
            Some(dec("0.0825"))
        );
        // 未知变体：回退到基名价格（variant fallback 显式标记，非静默）
        let est = p
            .estimate("tencent/hy3:preview", &counts(1_000_000, 0, 0, 0), at())
            .unwrap();
        assert_eq!(est.cost, dec("0.0825"), "无同变体条目 → 按基名价格估算");
        let matched = est.matched.expect("命中候选必须有元数据");
        assert_eq!(matched.match_mode, MatchMode::FullVariantFallback);
        assert_eq!(matched.raw_key, "tencent/hy3");
        // 只有 :free 条目时，其他变体不吃免费价（回退段仅接受无 variant 条目）
        let dir2 = std::env::temp_dir().join(format!("tokenscope-m5-var2-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir2);
        let snapshot2 = write(
            &dir2,
            "pricing-openrouter.json",
            r#"{"synced_at":"t","entries":[
                {"id":"tencent/hy3:free","name":"HY3 free",
                 "prompt":0,"completion":0,"cache_read":0,"cache_write":0}
            ]}"#,
        );
        let (p2, _) = Pricing::load(None, None, Some(&snapshot2));
        assert!(
            p2.estimate("tencent/hy3:preview", &counts(1, 0, 0, 0), at())
                .is_none()
        );
        std::fs::remove_dir_all(&dir).ok();
        std::fs::remove_dir_all(&dir2).ok();
    }

    // ── 缓存读取定价解析（RateSpec 三态）回归 ──────────────────

    /// 外置单条目 helper：base 四价（Option 语义经 from_options）。
    fn external_entry(toml_body: &str) -> (Pricing, Vec<String>) {
        use std::sync::atomic::{AtomicUsize, Ordering};
        static SEQ: AtomicUsize = AtomicUsize::new(0);
        let seq = SEQ.fetch_add(1, Ordering::Relaxed);
        let dir =
            std::env::temp_dir().join(format!("tokenscope-ratespec-{}-{seq}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let path = write(&dir, "pricing.toml", toml_body);
        let (p, warnings) = Pricing::load(Some(&path), None, None);
        std::fs::remove_dir_all(&dir).ok();
        (p, warnings)
    }

    #[test]
    fn test_ratespec_same_as_input_base_resolves_to_input_price() {
        // 计划不变量 3/4：显式 same_as_input 沿用输入价；显式 0 仍是免费；
        // Unknown 仍未知。三者互不混淆。
        let (p, w) = external_entry(
            r#"
[[model]]
prefix = "m/same-as-input"
input = 2.0
output = 10.0
cache_write = 0.0
cache_read = "same_as_input"

[[model]]
prefix = "m/free-read"
input = 2.0
output = 10.0
cache_read = 0.0

[[model]]
prefix = "m/unknown-read"
input = 2.0
output = 10.0
"#,
        );
        assert!(w.is_empty(), "{w:?}");
        let t = counts(1_000, 0, 0, 50_000);
        // same_as_input：cache_read 按输入价 2.0 计费 → 50_000 × 2 / 1e6 = 0.1
        let est = p.estimate("same-as-input", &t, at()).unwrap();
        assert!(est.complete, "same_as_input 解析后必须完整");
        assert_eq!(est.unknown.cache_read, 0);
        let cr = est
            .lines
            .iter()
            .find(|l| l.kind == CostLineKind::CacheRead)
            .unwrap();
        assert_eq!(cr.unit_price, Some(dec("2.0")));
        assert_eq!(cr.rate_kind, RateKind::SameAsInput);
        assert_eq!(est.cost, dec("0.102"));
        // 显式 0：免费（known），不是未知
        let est = p.estimate("free-read", &t, at()).unwrap();
        assert!(est.complete);
        let cr = est
            .lines
            .iter()
            .find(|l| l.kind == CostLineKind::CacheRead)
            .unwrap();
        assert_eq!(cr.unit_price, Some(dec("0.0")));
        assert_eq!(cr.rate_kind, RateKind::Fixed);
        assert_eq!(cr.subtotal, dec("0.0"));
        // Unknown：缺价 ≠ 免费
        let est = p.estimate("unknown-read", &t, at()).unwrap();
        assert!(!est.complete);
        assert_eq!(est.unknown.cache_read, 50_000);
        let cr = est
            .lines
            .iter()
            .find(|l| l.kind == CostLineKind::CacheRead)
            .unwrap();
        assert_eq!(cr.rate_kind, RateKind::Unknown);
        assert_eq!(cr.unit_price, None);
    }

    #[test]
    fn test_ratespec_same_as_input_follows_segment_and_schedule_input() {
        // 计划不变量 5：分段/峰谷档的 same_as_input 引用同层解析出的输入价。
        let (p, w) = external_entry(
            r#"
[[model]]
prefix = "tiered/sai"
input = 2.0
output = 10.0
cache_read = "same_as_input"

[[model.segment]]
label = ">272K"
min_tokens = 272001
input = 8.0
output = 30.0
cache_read = "same_as_input"

[[model]]
prefix = "sched/peak-sai"
input = 2.0
output = 10.0
cache_read = "same_as_input"

[[model.schedule]]
label = "peak"
timezone = "UTC"
[[model.schedule.period]]
start_time = "00:00"
end_time = "23:59"
input = 30.0
"#,
        );
        assert!(w.is_empty(), "{w:?}");
        let high = counts(0, 0, 0, 300_000);
        // 分段命中：分段 input=8 → cache_read 也是 8（SameAsInput 跟随同层输入价）
        let est = p.estimate("sai", &high, at()).unwrap();
        let cr = est
            .lines
            .iter()
            .find(|l| l.kind == CostLineKind::CacheRead)
            .unwrap();
        assert_eq!(cr.unit_price, Some(dec("8.0")));
        assert_eq!(cr.rate_kind, RateKind::SameAsInput);
        assert_eq!(est.segment_label.as_deref(), Some(">272K"));
        // 峰谷命中（无分段模型）：规则级 input=30 → cache_read 也是 30
        let est = p.estimate("peak-sai", &high, at()).unwrap();
        assert_eq!(
            est.matched.as_ref().unwrap().schedule_label.as_deref(),
            Some("peak")
        );
        let cr = est
            .lines
            .iter()
            .find(|l| l.kind == CostLineKind::CacheRead)
            .unwrap();
        assert_eq!(
            cr.unit_price,
            Some(dec("30.0")),
            "峰谷档内 same_as_input 跟随该档输入价"
        );
        // 低上下文走基础价 2.0
        let est = p.estimate("sai", &counts(0, 0, 0, 1_000), at()).unwrap();
        let cr = est
            .lines
            .iter()
            .find(|l| l.kind == CostLineKind::CacheRead)
            .unwrap();
        assert_eq!(cr.unit_price, Some(dec("2.0")));
    }

    #[test]
    fn test_ratespec_same_as_input_rejected_for_other_components() {
        // 计划不变量：SameAsInput 仅允许 cache_read，其他分项加载即拒绝。
        let (p, w) = external_entry(
            r#"
[[model]]
prefix = "bad/sai-input"
input = "same_as_input"
output = 10.0
"#,
        );
        assert_eq!(p.external_count(), 0, "非法声明必须整条拒绝");
        assert!(w.iter().any(|x| x.contains("same_as_input")), "{w:?}");
    }

    #[test]
    fn test_ratespec_missing_cache_read_with_zero_tokens_stays_complete() {
        // 计划 Task 1 Step 1：cache_read 缺价但请求 cache_read token 为 0
        // → 不因该字段标为不完整。
        let (p, w) = external_entry(
            r#"
[[model]]
prefix = "zero-cr/m"
input = 2.0
output = 10.0
"#,
        );
        assert!(w.is_empty());
        let est = p.estimate("m", &counts(1_000, 500, 0, 0), at()).unwrap();
        assert!(est.complete);
        assert_eq!(est.unknown.cache_read, 0);
    }

    #[test]
    fn test_ratespec_serde_wire_format() {
        // 线格式：Fixed → 规范十进制字符串（含 "0"）、SameAsInput →
        // "same_as_input"、Unknown → null；仍可读取原始 JSON 数字。
        assert_eq!(
            serde_json::to_value(PriceRates {
                cache_write_tiers: None,
                input: RateSpec::Fixed(dec("0.0")),
                output: RateSpec::Unknown,
                cache_write: RateSpec::SameAsInput,
                cache_read: RateSpec::Fixed(dec("1.5")),
            })
            .unwrap(),
            serde_json::json!({"input": "0", "output": null, "cache_write": "same_as_input", "cache_read": "1.5"})
        );
        let r: PriceRates = serde_json::from_str(r#"{"input": 1.5, "cache_read": null}"#).unwrap();
        assert_eq!(r.input, RateSpec::Fixed(dec("1.5")));
        assert_eq!(r.cache_read, RateSpec::Unknown);
        // 缺省字段 = Unknown（旧索引缺键兼容）
        let r: PriceRates = serde_json::from_str("{}").unwrap();
        assert_eq!(r, PriceRates::default());
    }

    #[test]
    fn test_index_v4_json_still_loads_as_v5_semantics() {
        // 计划不变量 10：旧索引可读——数字 → Fixed、null/缺失 → Unknown，
        // 结果语义不变；索引版本接受 v ≤ 5。
        let v4 = r#"{
            "v": 4, "sig": "s", "synced_at": "t", "warnings": [],
            "entries": [{
                "prefix": "m", "display": "vendor/m", "name": null, "tier": 1,
                "plan": {"base": {"input": 2.0, "output": null}},
                "input": 2.0, "output": null, "cache_write": null, "cache_read": null
            }]
        }"#;
        let index: PricingIndex = serde_json::from_str(v4).unwrap();
        let p = Pricing::from_index(&index);
        let plan = p.lookup("m").unwrap().plan;
        assert_eq!(plan.base.input, RateSpec::Fixed(dec("2.0")));
        assert_eq!(plan.base.output, RateSpec::Unknown);
        assert_eq!(plan.base.cache_read, RateSpec::Unknown);
    }

    /// v0.9.4：目录规则只确认「裸别名 ↔ 唯一可信完整 ID」，边界一律保守。
    /// 用**不在确认映射里**的模型，以免 (c) 类关系掩盖目录分支。
    #[test]
    fn canonical_identity_confirms_unique_bare_alias_only() {
        let dir = std::env::temp_dir().join(format!(
            "tokenscope-canonical-{}-{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        std::fs::create_dir_all(&dir).unwrap();
        let snap = write(
            &dir,
            "md.json",
            r#"{"v":4,"synced_at":"t","entries":[
                {"id":"anthropic/claude-opus-4-7","name":"Claude Opus 4.7","input":3.0,"output":15.0}
            ]}"#,
        );
        let (p, warnings) = Pricing::load(None, Some(&snap), None);
        assert!(warnings.is_empty(), "{warnings:?}");
        let canonical = "anthropic/claudeopus47";
        for spelling in [
            "claude-opus-4-7",
            "Claude_Opus_4.7",
            "claudeopus47",
            "anthropic/claude-opus-4-7",
            "Anthropic/Claude-Opus-4.7",
        ] {
            assert_eq!(p.canonical_identity_key(spelling), canonical, "{spelling}");
        }
        // 幂等：对规范键/结构键再归一结果不变。
        assert_eq!(p.canonical_identity_key(canonical), canonical);
        // 版本（前缀回退可命中同价也不合并）、变体、未确认渠道、空基名。
        assert_eq!(
            p.canonical_identity_key("claude-opus-4-7-20261101"),
            "claudeopus4720261101"
        );
        assert_eq!(
            p.canonical_identity_key("claude-opus-4-7:free"),
            "claudeopus47:free"
        );
        assert_eq!(
            p.canonical_identity_key("claude-opus-4-7:"),
            "claudeopus47:"
        );
        assert_eq!(
            p.canonical_identity_key("zenmux/claude-opus-4-7"),
            "zenmux/claudeopus47"
        );
        assert_eq!(p.canonical_identity_key("provider/---"), "provider/");
        // 无快照 → 结构身份（未确认别名保持旧行为）。
        let empty = Pricing::empty();
        assert_eq!(
            empty.canonical_identity_key("claude-opus-4-7"),
            "claudeopus47"
        );
        std::fs::remove_dir_all(&dir).ok();
    }

    /// v0.9.4 补修一：已核实别名对**先于**目录唯一候选判断——真实快照里
    /// 同末段有 24 个渠道候选（歧义）时仍归一；候选删减/乱序/无快照同样成立。
    #[test]
    fn canonical_identity_confirmed_alias_precedes_catalog() {
        let dir = std::env::temp_dir().join(format!(
            "tokenscope-canonical-confirmed-{}-{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        std::fs::create_dir_all(&dir).unwrap();
        let channels = [
            "anthropic",
            "openrouter",
            "zenmux",
            "deepinfra",
            "bedrock",
            "vertex",
            "azure",
            "groq",
            "together",
            "fireworks",
            "perplexity",
            "xai",
            "mistral",
            "cohere",
            "ai21",
            "nlpcloud",
            "replicate",
            "huggingface",
            "sambanova",
            "cerebras",
            "lambda",
            "ovhcloud",
            "scaleway",
            "upstage",
        ];
        let entries: Vec<String> = channels
            .iter()
            .map(|c| {
                format!(
                    r#"{{"id":"{c}/claude-fable-5.2","name":"Claude Fable 5.2","input":3.0,"output":15.0}}"#
                )
            })
            .collect();
        let canonical = "anthropic/claudefable52";
        let spellings = [
            "claude-fable-5-2",
            "Claude_Fable_5.2",
            "claudefable52",
            "anthropic/claude-fable-5.2",
            "Anthropic/Claude-Fable-5.2",
        ];
        // (a) 24 候选：目录判歧义，但确认映射优先。
        let snap = write(
            &dir,
            "md.json",
            &format!(
                r#"{{"v":4,"synced_at":"t","entries":[{}]}}"#,
                entries.join(",")
            ),
        );
        let (p, _) = Pricing::load(None, Some(&snap), None);
        for s in spellings {
            assert_eq!(p.canonical_identity_key(s), canonical, "24 候选 {s}");
        }
        assert_eq!(p.canonical_identity_key(canonical), canonical, "幂等");
        // (b) 候选删减到不含 anthropic 的 3 个渠道。
        let few: Vec<String> = entries.iter().skip(2).take(3).cloned().collect();
        let snap = write(
            &dir,
            "md.json",
            &format!(r#"{{"v":4,"synced_at":"t","entries":[{}]}}"#, few.join(",")),
        );
        let (p, _) = Pricing::load(None, Some(&snap), None);
        for s in spellings {
            assert_eq!(p.canonical_identity_key(s), canonical, "候选删减 {s}");
        }
        // (c) 乱序（anthropic 不在首位）。
        let mut shuffled = entries.clone();
        shuffled.rotate_left(7);
        shuffled.reverse();
        let snap = write(
            &dir,
            "md.json",
            &format!(
                r#"{{"v":4,"synced_at":"t","entries":[{}]}}"#,
                shuffled.join(",")
            ),
        );
        let (p, _) = Pricing::load(None, Some(&snap), None);
        for s in spellings {
            assert_eq!(p.canonical_identity_key(s), canonical, "乱序 {s}");
        }
        // (d) 完全没有价格快照：确认映射仍生效。
        let empty = Pricing::empty();
        for s in spellings {
            assert_eq!(empty.canonical_identity_key(s), canonical, "无快照 {s}");
        }
        // 精确键匹配：变体/日期后缀/未确认渠道前缀不命中映射。
        for (raw, expected) in [
            ("claude-fable-5-2:free", "claudefable52:free"),
            ("claude-fable-5-2:thinking", "claudefable52:thinking"),
            ("claude-fable-5-2:", "claudefable52:"),
            ("claude-fable-5-2-20261101", "claudefable5220261101"),
            ("zenmux/claude-fable-5-2", "zenmux/claudefable52"),
            ("claude-fable-5-3", "claudefable53"),
        ] {
            assert_eq!(empty.canonical_identity_key(raw), expected, "{raw}");
            assert_eq!(p.canonical_identity_key(raw), expected, "{raw}");
        }
        std::fs::remove_dir_all(&dir).ok();
    }

    /// v0.9.4：裸末段命中多个可信模型 = 歧义，不确认；各完整写法保持自身。
    #[test]
    fn canonical_identity_ambiguous_leaf_stays_structural() {
        let dir = std::env::temp_dir().join(format!(
            "tokenscope-canonical-amb-{}-{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        std::fs::create_dir_all(&dir).unwrap();
        let snap = write(
            &dir,
            "md.json",
            r#"{"v":4,"synced_at":"t","entries":[
                {"id":"anthropic/claude-opus-4-7","name":"A","input":3.0,"output":15.0},
                {"id":"mirror/claude-opus-4-7","name":"B","input":1.0,"output":5.0}
            ]}"#,
        );
        let (p, _) = Pricing::load(None, Some(&snap), None);
        assert_eq!(p.canonical_identity_key("claude-opus-4-7"), "claudeopus47");
        assert_eq!(
            p.canonical_identity_key("anthropic/claude-opus-4-7"),
            "anthropic/claudeopus47"
        );
        assert_eq!(
            p.canonical_identity_key("mirror/claude-opus-4-7"),
            "mirror/claudeopus47"
        );
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_model_policy_applies_same_as_input_without_overriding_explicit() {
        // 计划 Task 3：model_policy 只改写候选缺失的 cache_read 声明；
        // 已有明确数字/显式 0 的候选不得被覆盖；不生成新候选。
        let dir = std::env::temp_dir().join(format!("tokenscope-policy-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let snap = write(
            &dir,
            "pricing-modelsdev.json",
            r#"{"v":3,"synced_at":"t","entries":[
                {"id":"zenmux/gpt-5.4","name":null,"input":4.0,"output":20.0},
                {"id":"cortecs/gpt-5.4","name":"C","input":3.0,"output":18.0,"cache_read":0.3},
                {"id":"openai/gpt-5.4","name":null,"input":2.5,"output":15.0,"cache_read":0.0}
            ]}"#,
        );
        let toml = write(
            &dir,
            "pricing.toml",
            r#"
[[model_policy]]
prefix = "gpt-5.4"
cache_read = "same_as_input"
"#,
        );
        let (p, warnings) = Pricing::load(Some(&toml), Some(&snap), None);
        assert!(warnings.is_empty(), "{warnings:?}");
        // zenmux（缺 cache_read）被策略声明为沿用输入价；本请求下它是最高
        // 费用候选 → 主估算完整，cache_read 单价 = 该候选输入价 4.0。
        let est = p
            .estimate("gpt-5.4", &counts(1_000, 0, 0, 100_000), at())
            .unwrap();
        assert!(est.complete, "策略应用后 zenmux 必须完整可计价");
        let cr = est
            .lines
            .iter()
            .find(|l| l.kind == CostLineKind::CacheRead)
            .unwrap();
        assert_eq!(cr.unit_price, Some(dec("4.0")));
        assert_eq!(cr.rate_kind, RateKind::SameAsInput);
        // cortecs 的显式 0.3 与 openai 的显式 0（免费）未被覆盖
        let entries = p.entries();
        let cortecs = entries
            .iter()
            .find(|e| e.channel.as_deref() == Some("cortecs"))
            .unwrap();
        assert_eq!(cortecs.cache_read, Some(dec("0.3")));
        let openai = entries
            .iter()
            .find(|e| e.channel.as_deref() == Some("openai"))
            .unwrap();
        assert_eq!(openai.cache_read, Some(dec("0.0")), "显式 0 不得被策略覆盖");
        // 策略不生成新候选（外置条目数为 0）
        assert_eq!(p.external_count(), 0);
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_model_policy_channel_filter_and_miss_warning() {
        let dir = std::env::temp_dir().join(format!("tokenscope-policy2-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let snap = write(
            &dir,
            "pricing-modelsdev.json",
            r#"{"v":3,"synced_at":"t","entries":[
                {"id":"zenmux/gpt-5.4","name":null,"input":4.0,"output":20.0}
            ]}"#,
        );
        let toml = write(
            &dir,
            "pricing.toml",
            r#"
[[model_policy]]
prefix = "gpt-5.4"
channel = "nope"
cache_read = "same_as_input"
"#,
        );
        let (p, warnings) = Pricing::load(Some(&toml), Some(&snap), None);
        // 限定过严 → 明确告警，不静默制造价格
        assert!(
            warnings
                .iter()
                .any(|x| x.contains("model_policy") && x.contains("没有命中")),
            "{warnings:?}"
        );
        let est = p
            .estimate("gpt-5.4", &counts(1_000, 0, 0, 100_000), at())
            .unwrap();
        assert!(!est.complete, "未命中策略 → cache_read 仍未知");
        // T3：线上来源确实未提供 cache_read 时按 0 估算（与策略无关）。
        assert!(est.cache_price_zero_estimated);
        assert_eq!(est.unknown.cache_read, 0);
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_model_policy_invalid_value_warns() {
        let dir = std::env::temp_dir().join(format!("tokenscope-policy3-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let toml = write(
            &dir,
            "pricing.toml",
            r#"
[[model_policy]]
prefix = "some-model"
cache_read = "free"
"#,
        );
        let (p, warnings) = Pricing::load(Some(&toml), None, None);
        assert_eq!(p.external_count(), 0);
        assert!(
            warnings
                .iter()
                .any(|x| x.contains("不支持的 cache_read 值")),
            "{warnings:?}"
        );
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_candidate_selection_prefers_complete_over_higher_partial() {
        // 计划 Task 4 Step 2：候选比较不得把缺价分项按 0 与完整候选比较——
        // 先在完整候选中取最高；没有完整候选才回退部分候选最高。
        // input/output 更高但 cache_read 缺失的候选不得赢下带 cache_read
        // token 的请求（那会制造可避免的 unknown）。
        let mut p = Pricing::empty();
        for (raw, i, o, cr) in [
            ("zenmux/gpt-5.4", dec("4.0"), dec("20.0"), None), // 更贵，cache_read 缺失
            ("cortecs/gpt-5.4", dec("3.0"), dec("18.0"), Some(dec("0.3"))), // 完整
        ] {
            p.add_entry(Entry {
                prefix: match_key(raw),
                display: raw.to_string(),
                name: None,
                plan: PricePlan {
                    base: PriceRates {
                        cache_write_tiers: None,
                        input: RateSpec::Fixed(i),
                        output: RateSpec::Fixed(o),
                        cache_write: RateSpec::Fixed(dec("0.0")),
                        cache_read: RateSpec::fixed_or_unknown(cr),
                    },
                    ..Default::default()
                },
                tier: TIER_OPENROUTER,
            });
        }
        let t = counts(1_000, 0, 0, 100_000);
        let est = p.estimate("gpt-5.4", &t, at()).unwrap();
        // 主结果 = 完整候选 cortecs（不是部分候选 zenmux）
        assert_eq!(
            est.matched.as_ref().unwrap().channel.as_deref(),
            Some("cortecs")
        );
        assert!(est.complete, "完整候选胜出时不得有 unknown");
        assert_eq!(est.unknown.cache_read, 0);
        assert_eq!(
            est.matched.as_ref().unwrap().reason,
            "highest_complete_cost"
        );
        // 诊断：1 个不完整候选被排除
        let m = est.matched.as_ref().unwrap();
        assert_eq!(m.complete_candidate_count, 1);
        assert_eq!(m.incomplete_candidate_count, 1);
        assert_eq!(m.incomplete_candidates_excluded, 1);
        // 排除警告结构化可见
        assert!(
            est.excluded_candidate_warning
                .as_deref()
                .is_some_and(|w| w.contains("zenmux") && w.contains("未参与主估算"))
        );
        // 费用 = cortecs 全价：1_000×3.0/1e6 + 100_000×0.3/1e6
        assert_eq!(est.cost, dec("0.033"));
    }

    #[test]
    fn test_candidate_selection_partial_fallback_when_no_complete() {
        // 所有候选都缺 cache_read → 回退已知费用最高者，unknown 保持非零。
        let mut p = Pricing::empty();
        for (raw, i, o) in [("a/m", dec("4"), dec("20")), ("b/m", dec("3"), dec("18"))] {
            p.add_entry(Entry {
                prefix: match_key(raw),
                display: raw.to_string(),
                name: None,
                plan: PricePlan {
                    base: PriceRates {
                        cache_write_tiers: None,
                        input: RateSpec::Fixed(i),
                        output: RateSpec::Fixed(o),
                        cache_write: RateSpec::Fixed(dec("0.0")),
                        cache_read: RateSpec::Unknown,
                    },
                    ..Default::default()
                },
                tier: TIER_OPENROUTER,
            });
        }
        let t = counts(1_000, 0, 0, 100_000);
        let est = p.estimate("m", &t, at()).unwrap();
        assert_eq!(est.matched.as_ref().unwrap().channel.as_deref(), Some("a"));
        assert_eq!(est.matched.as_ref().unwrap().reason, "highest_partial_cost");
        assert!(!est.complete);
        // T3：线上缺缓存价按 0 估算（token 已按 0 计入，不再进未知）。
        assert!(est.cache_price_zero_estimated);
        assert_eq!(est.unknown.cache_read, 0);
        assert_eq!(est.cost, dec("0.004"), "{}", est.cost);
        // 无完整候选 → 无"排除"不确定性提示（部分候选本就参与了主估算）
        assert!(est.excluded_candidate_warning.is_none());
        assert_eq!(est.matched.as_ref().unwrap().complete_candidate_count, 0);
        assert_eq!(
            est.matched.as_ref().unwrap().incomplete_candidates_excluded,
            0
        );
    }

    #[test]
    fn test_candidate_selection_complete_preferred_only_with_cache_read_tokens() {
        // 计划 Task 1：cache_read token 为 0 时，缺 cache_read 分项不影响
        // 完整性——此时所有候选都"完整"，比较回退到费用（input/output 更高
        // 的候选按旧语义胜出），且无排除警告。
        let mut p = Pricing::empty();
        for (raw, i, o, cr) in [
            ("zenmux/gpt-5.4", dec("4.0"), dec("20.0"), None),
            ("cortecs/gpt-5.4", dec("3.0"), dec("18.0"), Some(dec("0.3"))),
        ] {
            p.add_entry(Entry {
                prefix: match_key(raw),
                display: raw.to_string(),
                name: None,
                plan: PricePlan {
                    base: PriceRates {
                        cache_write_tiers: None,
                        input: RateSpec::Fixed(i),
                        output: RateSpec::Fixed(o),
                        cache_write: RateSpec::Fixed(dec("0.0")),
                        cache_read: RateSpec::fixed_or_unknown(cr),
                    },
                    ..Default::default()
                },
                tier: TIER_OPENROUTER,
            });
        }
        let t = counts(1_000, 500, 0, 0);
        let est = p.estimate("gpt-5.4", &t, at()).unwrap();
        assert_eq!(
            est.matched.as_ref().unwrap().channel.as_deref(),
            Some("zenmux")
        );
        assert!(est.complete);
        assert!(est.excluded_candidate_warning.is_none());
    }

    // ── R01：OpenRouter 数值缓存价保留（全计划审核 Task 1）──────────

    #[test]
    fn test_openrouter_base_cache_rates_preserved() {
        let dir = std::env::temp_dir().join(format!("tokenscope-r01-or-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let snap = write(
            &dir,
            "pricing-openrouter.json",
            r#"{"v":2,"synced_at":"t","entries":[
                {"id":"or/model","name":null,
                 "prompt":0.000002,"completion":0.000003,
                 "cache_read":0.0000005,"cache_write":0}
            ]}"#,
        );
        let (p, warnings) = Pricing::load(None, None, Some(&snap));
        assert!(warnings.is_empty(), "{warnings:?}");
        let plan = p.lookup("model").unwrap().plan;
        // 数值缓存价保留并 ×1e6 统一为 USD/百万 token：read 0.5/M、write 显式 0
        assert_eq!(plan.base.input, RateSpec::Fixed(dec("2.0")));
        assert_eq!(plan.base.output, RateSpec::Fixed(dec("3.0")));
        assert_eq!(plan.base.cache_read, RateSpec::Fixed(dec("0.5")));
        assert_eq!(plan.base.cache_write, RateSpec::Fixed(dec("0.0")));
        // 端到端：input 1M + cache_read 1M → $2.5，完整
        let est = p
            .estimate("or/model", &counts(1_000_000, 0, 0, 1_000_000), at())
            .unwrap();
        assert!(est.complete);
        assert_eq!(est.unknown.cache_read, 0);
        assert_eq!(est.cost, dec("2.5"));
        let cr = est
            .lines
            .iter()
            .find(|l| l.kind == CostLineKind::CacheRead)
            .unwrap();
        assert_eq!(cr.unit_price, Some(dec("0.5")));
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_openrouter_missing_and_explicit_zero_cache_rates() {
        let dir = std::env::temp_dir().join(format!("tokenscope-r01-or2-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let snap = write(
            &dir,
            "pricing-openrouter.json",
            r#"{"v":2,"synced_at":"t","entries":[
                {"id":"or/missing","name":null,"prompt":0.000001,"completion":0.000002},
                {"id":"or/free","name":null,"prompt":0.000001,"completion":0.000002,"cache_read":0}
            ]}"#,
        );
        let (p, warnings) = Pricing::load(None, None, Some(&snap));
        assert!(warnings.is_empty(), "{warnings:?}");
        // 缺失 → Unknown（不猜 0/输入价）
        let plan = p.lookup("missing").unwrap().plan;
        assert_eq!(plan.base.cache_read, RateSpec::Unknown);
        assert_eq!(plan.base.cache_write, RateSpec::Unknown);
        // 显式 0 → Fixed(0) 免费
        let plan = p.lookup("free").unwrap().plan;
        assert_eq!(plan.base.cache_read, RateSpec::Fixed(dec("0.0")));
        // override 未声明缓存价 → 继承同条目基础值（分段缺键回退基础）
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_openrouter_override_inherits_base_cache_rates() {
        let dir = std::env::temp_dir().join(format!("tokenscope-r01-or3-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let snap = write(
            &dir,
            "pricing-openrouter.json",
            r#"{"v":2,"synced_at":"t","entries":[
                {"id":"or/tier","name":null,
                 "prompt":0.000002,"completion":0.000003,
                 "cache_read":0.0000005,"cache_write":0,
                 "overrides":[{"min_prompt_tokens":1000000,"prompt":0.000004,"completion":0.000006}]}
            ]}"#,
        );
        let (p, warnings) = Pricing::load(None, None, Some(&snap));
        assert!(warnings.is_empty(), "{warnings:?}");
        // basis 2M 命中 override 段；段未声明缓存价 → 继承基础 read 0.5 / write 0
        let est = p
            .estimate("tier", &counts(2_000_000, 0, 0, 1_000_000), at())
            .unwrap();
        assert!(est.complete, "override 段继承基础缓存价后必须完整");
        let cr = est
            .lines
            .iter()
            .find(|l| l.kind == CostLineKind::CacheRead)
            .unwrap();
        assert_eq!(cr.unit_price, Some(dec("0.5")));
        // 段内 input 4/M、read 继承 0.5/M → 2M×4 + 1M×0.5 = 8.5
        assert_eq!(est.cost, dec("8.5"));
        std::fs::remove_dir_all(&dir).ok();
    }

    // R01 冷启动索引回归已迁至 tests/pricing_index_restart.rs（F07）：
    // 同进程 PRICE_CACHE 会吞掉磁盘篡改，必须用隔离子进程真实走磁盘链路。

    // ── R02：时间档选择——当前时刻适用规则优先于基础档，完整性优先 ──

    /// 外置单模型 helper。
    fn pricing_with_plan(raw: &str, plan: PricePlan) -> Pricing {
        let mut p = Pricing::empty();
        p.add_entry(Entry {
            prefix: match_key(raw),
            display: raw.to_string(),
            name: None,
            plan,
            tier: TIER_EXTERNAL,
        });
        p
    }

    #[test]
    fn test_valley_rate_overrides_base_before_channel_selection() {
        // 谷价 $2 命中时 A 的适用价是 $2（不是基础 $10）；12:00 应选 B/$5，
        // 21:00（规则不适用）回 A/$10。开始含入、结束排除。
        let a = PricePlan {
            base: PriceRates {
                cache_write_tiers: None,
                input: RateSpec::Fixed(dec("10.0")),
                ..Default::default()
            },
            schedules: vec![PriceSchedule {
                label: Some("valley".into()),
                timezone: Some("UTC".into()),
                periods: vec![SchedulePeriod {
                    label: None,
                    start_time: "08:00".into(),
                    end_time: "20:00".into(),
                    weekdays: None,
                    prices: PriceRates {
                        cache_write_tiers: None,
                        input: RateSpec::Fixed(dec("2.0")),
                        ..Default::default()
                    },
                }],
                ..Default::default()
            }],
            ..Default::default()
        };
        let b = PricePlan {
            base: PriceRates {
                cache_write_tiers: None,
                input: RateSpec::Fixed(dec("5.0")),
                ..Default::default()
            },
            ..Default::default()
        };
        let mut p = Pricing::empty();
        p.add_entry(Entry {
            prefix: match_key("chan-a/m"),
            display: "chan-a/m".into(),
            name: None,
            plan: a,
            tier: TIER_EXTERNAL,
        });
        p.add_entry(Entry {
            prefix: match_key("chan-b/m"),
            display: "chan-b/m".into(),
            name: None,
            plan: b,
            tier: TIER_EXTERNAL,
        });
        let t = counts(1_000_000, 0, 0, 0);
        // 12:00 UTC：A 适用谷价 $2，但 B $5 更高 → 选 B
        let noon: jiff::Timestamp = "2026-01-05T12:00:00Z".parse().unwrap();
        let est = p.estimate("m", &t, noon).unwrap();
        assert_eq!(est.matched.as_ref().unwrap().raw_key, "chan-b/m");
        assert_eq!(est.cost, dec("5"));
        // 21:00 UTC：规则不适用，A 回基础 $10 > B $5 → 选 A
        let night: jiff::Timestamp = "2026-01-05T21:00:00Z".parse().unwrap();
        let est = p.estimate("m", &t, night).unwrap();
        assert_eq!(est.matched.as_ref().unwrap().raw_key, "chan-a/m");
        assert_eq!(est.cost, dec("10"));
        // 开始含入：08:00 整命中谷价 → B
        let start: jiff::Timestamp = "2026-01-05T08:00:00Z".parse().unwrap();
        let est = p.estimate("m", &t, start).unwrap();
        assert_eq!(est.matched.as_ref().unwrap().raw_key, "chan-b/m");
        // 结束排除：20:00 整不在 [08:00,20:00) → A 基础
        let end: jiff::Timestamp = "2026-01-05T20:00:00Z".parse().unwrap();
        let est = p.estimate("m", &t, end).unwrap();
        assert_eq!(est.matched.as_ref().unwrap().raw_key, "chan-a/m");
    }

    #[test]
    fn test_complete_schedule_precedes_higher_partial_schedule() {
        // 同渠道两个适用规则：partial(input=10, read 缺)、complete(input=2, read=1)。
        // input 1M + read 1M → 必须选完整 $3，不得按已知小计选 partial $10。
        let plan = PricePlan {
            base: PriceRates {
                cache_write_tiers: None,
                input: RateSpec::Fixed(dec("99.0")),
                ..Default::default()
            },
            schedules: vec![
                PriceSchedule {
                    label: Some("partial-rule".into()),
                    timezone: Some("UTC".into()),
                    periods: vec![SchedulePeriod {
                        label: None,
                        start_time: "00:00".into(),
                        end_time: "23:59".into(),
                        weekdays: None,
                        prices: PriceRates {
                            cache_write_tiers: None,
                            input: RateSpec::Fixed(dec("10.0")),
                            ..Default::default()
                        },
                    }],
                    ..Default::default()
                },
                PriceSchedule {
                    label: Some("complete-rule".into()),
                    timezone: Some("UTC".into()),
                    periods: vec![SchedulePeriod {
                        label: None,
                        start_time: "00:00".into(),
                        end_time: "23:59".into(),
                        weekdays: None,
                        prices: PriceRates {
                            cache_write_tiers: None,
                            input: RateSpec::Fixed(dec("2.0")),
                            cache_read: RateSpec::Fixed(dec("1.0")),
                            ..Default::default()
                        },
                    }],
                    ..Default::default()
                },
            ],
            ..Default::default()
        };
        let p = pricing_with_plan("solo/m", plan);
        let est = p
            .estimate("m", &counts(1_000_000, 0, 0, 1_000_000), at())
            .unwrap();
        assert!(est.complete, "完整规则必须胜出");
        assert_eq!(est.unknown.cache_read, 0);
        assert_eq!(est.cost, dec("3"), "选 complete $3，实际 {}", est.cost);
        assert_eq!(
            est.matched.as_ref().unwrap().schedule_label.as_deref(),
            Some("complete-rule")
        );
        // 候选内被排除的不完整规则披露（独立诊断，不冒充渠道计数）
        assert_eq!(est.excluded_incomplete_schedules, 1);
    }

    #[test]
    fn test_schedule_selection_all_partial_and_zero_token_unknown() {
        // 没有完整规则 → 已知小计最高者胜；缺价分项零 token 不影响完整性。
        let plan = PricePlan {
            base: PriceRates {
                cache_write_tiers: None,
                input: RateSpec::Fixed(dec("1.0")),
                ..Default::default()
            },
            schedules: vec![
                PriceSchedule {
                    label: Some("higher-partial".into()),
                    timezone: Some("UTC".into()),
                    periods: vec![SchedulePeriod {
                        label: None,
                        start_time: "00:00".into(),
                        end_time: "23:59".into(),
                        weekdays: None,
                        prices: PriceRates {
                            cache_write_tiers: None,
                            input: RateSpec::Fixed(dec("8.0")),
                            cache_read: RateSpec::Unknown,
                            ..Default::default()
                        },
                    }],
                    ..Default::default()
                },
                PriceSchedule {
                    label: Some("lower-partial".into()),
                    timezone: Some("UTC".into()),
                    periods: vec![SchedulePeriod {
                        label: None,
                        start_time: "00:00".into(),
                        end_time: "23:59".into(),
                        weekdays: None,
                        prices: PriceRates {
                            cache_write_tiers: None,
                            input: RateSpec::Fixed(dec("3.0")),
                            cache_read: RateSpec::Fixed(dec("0.2")),
                            ..Default::default()
                        },
                    }],
                    ..Default::default()
                },
            ],
            ..Default::default()
        };
        let p = pricing_with_plan("solo/p", plan);
        // read 1M：lower 有 read 价 → 完整 $3.2；higher 缺 read → 不完整。
        // 完整优先 → lower 胜，higher 被排除披露。
        let est = p
            .estimate("p", &counts(1_000_000, 0, 0, 1_000_000), at())
            .unwrap();
        assert!(est.complete);
        assert_eq!(est.cost, dec("3.2"));
        assert_eq!(
            est.matched.as_ref().unwrap().schedule_label.as_deref(),
            Some("lower-partial")
        );
        assert_eq!(est.excluded_incomplete_schedules, 1);
        // read 0 token：higher 的缺价分项零 token → 按不变量 3 仍完整，
        // 两规则皆完整 → 按费用比 8 > 3.2 → higher 胜，无排除诊断
        let est = p.estimate("p", &counts(1_000_000, 0, 0, 0), at()).unwrap();
        assert!(est.complete);
        assert_eq!(est.cost, dec("8"));
        assert_eq!(
            est.matched.as_ref().unwrap().schedule_label.as_deref(),
            Some("higher-partial")
        );
        assert_eq!(est.excluded_incomplete_schedules, 0);
    }

    // ── F02：未命中的空时间规则不得把基础价重新带入竞争 ──

    /// 双规则 A（谷 period + 独立晚峰 period）+ 固定价 B 的竞争场景。
    fn valley_peak_pricing() -> Pricing {
        let a = PricePlan {
            base: PriceRates {
                cache_write_tiers: None,
                input: RateSpec::Fixed(dec("10.0")),
                ..Default::default()
            },
            schedules: vec![
                PriceSchedule {
                    label: Some("valley".into()),
                    timezone: Some("UTC".into()),
                    periods: vec![SchedulePeriod {
                        label: None,
                        start_time: "08:00".into(),
                        end_time: "20:00".into(),
                        weekdays: None,
                        prices: PriceRates {
                            cache_write_tiers: None,
                            input: RateSpec::Fixed(dec("2.0")),
                            ..Default::default()
                        },
                    }],
                    ..Default::default()
                },
                PriceSchedule {
                    label: Some("peak".into()),
                    timezone: Some("UTC".into()),
                    periods: vec![SchedulePeriod {
                        label: None,
                        start_time: "20:00".into(),
                        end_time: "23:00".into(),
                        weekdays: None,
                        prices: PriceRates {
                            cache_write_tiers: None,
                            input: RateSpec::Fixed(dec("15.0")),
                            ..Default::default()
                        },
                    }],
                    ..Default::default()
                },
            ],
            ..Default::default()
        };
        let b = PricePlan {
            base: PriceRates {
                cache_write_tiers: None,
                input: RateSpec::Fixed(dec("5.0")),
                ..Default::default()
            },
            ..Default::default()
        };
        let mut p = Pricing::empty();
        p.add_entry(Entry {
            prefix: match_key("chan-a/m"),
            display: "chan-a/m".into(),
            name: None,
            plan: a,
            tier: TIER_EXTERNAL,
        });
        p.add_entry(Entry {
            prefix: match_key("chan-b/m"),
            display: "chan-b/m".into(),
            name: None,
            plan: b,
            tier: TIER_EXTERNAL,
        });
        p
    }

    #[test]
    fn test_unmatched_empty_schedule_does_not_reintroduce_base() {
        // A base=10、谷 UTC[08:00,20:00)=2、独立晚峰 [20:00,23:00)=15；B 固定 5。
        // 未命中的空规则不得凭空成为另一套基础价：12:00 只有谷命中（$2）→
        // B/$5 完整最高（peak 标签不得贴到中午请求）；20:00 峰开始含入 →
        // A/$15；23:00 两规则均不适用 → 默认计划 A/$10（结束排除）。
        let p = valley_peak_pricing();
        let t = counts(1_000_000, 0, 0, 0);
        let noon: jiff::Timestamp = "2026-01-05T12:00:00Z".parse().unwrap();
        let est = p.estimate("m", &t, noon).unwrap();
        assert_eq!(
            est.matched.as_ref().unwrap().raw_key,
            "chan-b/m",
            "谷命中的 A/$2 低于 B/$5，未命中的空 peak 规则不得重引基础 $10"
        );
        assert_eq!(est.cost, dec("5"));
        assert_ne!(
            est.matched.as_ref().unwrap().schedule_label.as_deref(),
            Some("peak"),
            "未命中规则的标签不得贴到中午请求"
        );
        // 20:00：谷结束排除、峰开始含入 → A/$15
        let peak_start: jiff::Timestamp = "2026-01-05T20:00:00Z".parse().unwrap();
        let est = p.estimate("m", &t, peak_start).unwrap();
        assert_eq!(est.matched.as_ref().unwrap().raw_key, "chan-a/m");
        assert_eq!(est.cost, dec("15"));
        assert_eq!(
            est.matched.as_ref().unwrap().schedule_label.as_deref(),
            Some("peak")
        );
        // 23:00：峰结束排除，两规则均不适用 → 默认计划基础 $10
        let after: jiff::Timestamp = "2026-01-05T23:00:00Z".parse().unwrap();
        let est = p.estimate("m", &t, after).unwrap();
        assert_eq!(est.matched.as_ref().unwrap().raw_key, "chan-a/m");
        assert_eq!(est.cost, dec("10"));
        assert_eq!(
            est.matched.as_ref().unwrap().schedule_label.as_deref(),
            None,
            "未命中规则被跳过后不得再贴时间档标签"
        );
    }

    #[test]
    fn test_explicit_schedule_default_remains_applicable() {
        // 规则级**明确声明**的默认价格（Fixed 含显式 0）= 适用，即使没有
        // period 命中；不可与空规则一起被跳过。
        let plan_with_default = |default: Decimal| PricePlan {
            base: PriceRates {
                cache_write_tiers: None,
                input: RateSpec::Fixed(dec("10.0")),
                ..Default::default()
            },
            schedules: vec![PriceSchedule {
                label: Some("flat-default".into()),
                timezone: Some("UTC".into()),
                // period 只在凌晨命中；测试时刻 10:00 不命中。
                periods: vec![SchedulePeriod {
                    label: None,
                    start_time: "00:00".into(),
                    end_time: "06:00".into(),
                    weekdays: None,
                    prices: PriceRates {
                        cache_write_tiers: None,
                        input: RateSpec::Fixed(dec("2.0")),
                        ..Default::default()
                    },
                }],
                prices: PriceRates {
                    cache_write_tiers: None,
                    input: RateSpec::Fixed(default),
                    ..Default::default()
                },
                ..Default::default()
            }],
            ..Default::default()
        };
        let mut p = Pricing::empty();
        p.add_entry(Entry {
            prefix: match_key("chan-a/m"),
            display: "chan-a/m".into(),
            name: None,
            plan: plan_with_default(dec("7")),
            tier: TIER_EXTERNAL,
        });
        p.add_entry(Entry {
            prefix: match_key("chan-b/m"),
            display: "chan-b/m".into(),
            name: None,
            plan: PricePlan {
                base: PriceRates {
                    cache_write_tiers: None,
                    input: RateSpec::Fixed(dec("5.0")),
                    ..Default::default()
                },
                ..Default::default()
            },
            tier: TIER_EXTERNAL,
        });
        p.add_entry(Entry {
            prefix: match_key("chan-c/m"),
            display: "chan-c/m".into(),
            name: None,
            plan: plan_with_default(dec("0")),
            tier: TIER_EXTERNAL,
        });
        let ten: jiff::Timestamp = "2026-01-05T10:00:00Z".parse().unwrap();
        let est = p.estimate("m", &counts(1_000_000, 0, 0, 0), ten).unwrap();
        // 显式默认 7 生效 → A/$7 完整最高（显式 0 生效 → C/$0 最低）；
        // 若声明不被承认：A/C 被跳过回基础 $10 → A 基础胜出 → 断言失败。
        assert_eq!(est.matched.as_ref().unwrap().raw_key, "chan-a/m");
        assert_eq!(est.cost, dec("7"));
        assert_eq!(
            est.matched.as_ref().unwrap().schedule_label.as_deref(),
            Some("flat-default")
        );
    }

    #[test]
    fn test_schedule_default_same_as_input_declares_rule() {
        // 规则级 cache_read = same_as_input 同样算明确声明：无 period 命中
        // 时规则仍适用，缓存读按该层最终输入价计。
        let a = PricePlan {
            base: PriceRates {
                cache_write_tiers: None,
                input: RateSpec::Fixed(dec("10.0")),
                ..Default::default()
            },
            schedules: vec![PriceSchedule {
                label: Some("sar-default".into()),
                timezone: Some("UTC".into()),
                periods: vec![SchedulePeriod {
                    label: None,
                    start_time: "00:00".into(),
                    end_time: "06:00".into(),
                    weekdays: None,
                    prices: PriceRates {
                        cache_write_tiers: None,
                        input: RateSpec::Fixed(dec("2.0")),
                        ..Default::default()
                    },
                }],
                prices: PriceRates {
                    cache_write_tiers: None,
                    cache_read: RateSpec::SameAsInput,
                    ..Default::default()
                },
                ..Default::default()
            }],
            ..Default::default()
        };
        let b = PricePlan {
            base: PriceRates {
                cache_write_tiers: None,
                input: RateSpec::Fixed(dec("5.0")),
                cache_read: RateSpec::Fixed(dec("1.0")),
                ..Default::default()
            },
            ..Default::default()
        };
        let mut p = Pricing::empty();
        p.add_entry(Entry {
            prefix: match_key("chan-a/m"),
            display: "chan-a/m".into(),
            name: None,
            plan: a,
            tier: TIER_EXTERNAL,
        });
        p.add_entry(Entry {
            prefix: match_key("chan-b/m"),
            display: "chan-b/m".into(),
            name: None,
            plan: b,
            tier: TIER_EXTERNAL,
        });
        let ten: jiff::Timestamp = "2026-01-05T10:00:00Z".parse().unwrap();
        let est = p
            .estimate("m", &counts(1_000_000, 0, 0, 1_000_000), ten)
            .unwrap();
        // A：read = 输入价 10 → 1M×10 + 1M×10 = $20 完整；B = 5 + 1 = $6。
        // 若 SameAsInput 不算声明：A 被跳过 → read 缺价不完整 → B 胜 → 红。
        assert_eq!(est.matched.as_ref().unwrap().raw_key, "chan-a/m");
        assert!(est.complete);
        assert_eq!(est.cost, dec("20"));
        let cr = est
            .lines
            .iter()
            .find(|l| l.kind == CostLineKind::CacheRead)
            .unwrap();
        assert_eq!(cr.unit_price, Some(dec("10.0")));
        assert_eq!(cr.rate_kind, RateKind::SameAsInput);
    }

    #[test]
    fn test_schedule_default_segment_requires_matching_basis() {
        // 规则分段的显式覆盖只在**当前 prompt 命中该段**时才算声明；
        // 不适用分段的存在不能代替实际命中。
        let a = PricePlan {
            base: PriceRates {
                cache_write_tiers: None,
                input: RateSpec::Fixed(dec("10.0")),
                ..Default::default()
            },
            schedules: vec![PriceSchedule {
                label: Some("long".into()),
                timezone: Some("UTC".into()),
                segments: vec![PriceSegment {
                    label: Some(">272K".into()),
                    min_tokens: 300_000,
                    max_tokens: None,
                    prices: PriceRates {
                        cache_write_tiers: None,
                        input: RateSpec::Fixed(dec("8.0")),
                        ..Default::default()
                    },
                }],
                ..Default::default()
            }],
            ..Default::default()
        };
        let b = PricePlan {
            base: PriceRates {
                cache_write_tiers: None,
                input: RateSpec::Fixed(dec("5.0")),
                ..Default::default()
            },
            ..Default::default()
        };
        let mut p = Pricing::empty();
        p.add_entry(Entry {
            prefix: match_key("chan-a/m"),
            display: "chan-a/m".into(),
            name: None,
            plan: a,
            tier: TIER_EXTERNAL,
        });
        p.add_entry(Entry {
            prefix: match_key("chan-b/m"),
            display: "chan-b/m".into(),
            name: None,
            plan: b,
            tier: TIER_EXTERNAL,
        });
        let ten: jiff::Timestamp = "2026-01-05T10:00:00Z".parse().unwrap();
        // basis 350K 命中 >300K 段 → 声明成立 → A input $8 → cost 0.35M×8 = 2.8
        let est = p.estimate("m", &counts(350_000, 0, 0, 0), ten).unwrap();
        assert_eq!(est.matched.as_ref().unwrap().raw_key, "chan-a/m");
        assert_eq!(est.cost, dec("2.8"));
        assert_eq!(
            est.matched.as_ref().unwrap().schedule_label.as_deref(),
            Some("long")
        );
        // basis 100K 未命中段 → 无声明 → 规则跳过 → 默认计划基础 $10
        // → cost 0.1M×10 = 1.0，不得贴 long 标签
        let est = p.estimate("m", &counts(100_000, 0, 0, 0), ten).unwrap();
        assert_eq!(est.matched.as_ref().unwrap().raw_key, "chan-a/m");
        assert_eq!(est.cost, dec("1"));
        assert_eq!(
            est.matched.as_ref().unwrap().schedule_label.as_deref(),
            None,
            "分段未命中时规则被跳过，不得贴时间档标签"
        );
    }

    #[test]
    fn test_weekday_mismatch_skips_undeclared_rule() {
        // 星期不匹配 = period 未命中：无显式声明的空规则跳过（回默认计划），
        // 匹配日命中时规则正常生效。
        let a = PricePlan {
            base: PriceRates {
                cache_write_tiers: None,
                input: RateSpec::Fixed(dec("10.0")),
                ..Default::default()
            },
            schedules: vec![PriceSchedule {
                label: Some("sunday-only".into()),
                timezone: Some("UTC".into()),
                periods: vec![SchedulePeriod {
                    label: None,
                    start_time: "00:00".into(),
                    end_time: "23:59".into(),
                    weekdays: Some(vec!["sun".into()]),
                    prices: PriceRates {
                        cache_write_tiers: None,
                        input: RateSpec::Fixed(dec("2.0")),
                        ..Default::default()
                    },
                }],
                ..Default::default()
            }],
            ..Default::default()
        };
        let p = pricing_with_plan("solo/w", a);
        // 周一（2026-01-05）：规则跳过 → 基础 $10，无时间档标签
        let monday: jiff::Timestamp = "2026-01-05T10:00:00Z".parse().unwrap();
        let est = p
            .estimate("w", &counts(1_000_000, 0, 0, 0), monday)
            .unwrap();
        assert_eq!(est.cost, dec("10"));
        assert_eq!(
            est.matched.as_ref().unwrap().schedule_label.as_deref(),
            None,
            "星期不匹配的空规则不得贴标签重引基础价"
        );
        // 周日（2026-01-04）：规则命中 → $2
        let sunday: jiff::Timestamp = "2026-01-04T10:00:00Z".parse().unwrap();
        let est = p
            .estimate("w", &counts(1_000_000, 0, 0, 0), sunday)
            .unwrap();
        assert_eq!(est.cost, dec("2"));
        assert_eq!(
            est.matched.as_ref().unwrap().schedule_label.as_deref(),
            Some("sunday-only")
        );
    }

    // ── R06：非法（非有限/负）单价不得进入估算 ──────────────────────

    #[test]
    fn test_nonfinite_price_rejected_toml() {
        // TOML nan/inf/-inf 显式数值 → 整条候选拒绝并给出定位 warning
        let (p, warnings) = external_entry(
            r#"
[[model]]
prefix = "bad/nan"
input = nan
output = 1.0

[[model]]
prefix = "bad/inf"
input = inf

[[model]]
prefix = "bad/-inf"
output = -inf

[[model]]
prefix = "ok/zero"
input = 0.0
output = 2.0
"#,
        );
        assert_eq!(p.external_count(), 1, "仅合法条目保留");
        assert!(p.lookup("nan").is_none());
        assert!(p.lookup("inf").is_none());
        assert!(p.lookup("-inf").is_none());
        // 合法 0 保留
        assert_eq!(
            p.lookup("zero").unwrap().plan.base.input,
            RateSpec::Fixed(dec("0.0"))
        );
        assert!(
            warnings
                .iter()
                .any(|w| w.contains("bad/nan") && w.contains("非法")),
            "{warnings:?}"
        );
        assert!(
            warnings.iter().any(|w| w.contains("bad/inf")),
            "{warnings:?}"
        );
        assert!(
            warnings.iter().any(|w| w.contains("bad/-inf")),
            "{warnings:?}"
        );
    }

    #[test]
    fn test_invalid_base_not_restored_by_degradation() {
        // models.dev 快照 input=-2：不能"降级只留基础价"地恢复非法数值，
        // 必须拒绝该条目并给出 warning；合法条目继续参与。
        let dir = std::env::temp_dir().join(format!("tokenscope-r06-md-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let snap = write(
            &dir,
            "pricing-modelsdev.json",
            r#"{"v":3,"synced_at":"t","entries":[
                {"id":"prov/neg","name":null,"input":-2.0,"output":3.0},
                {"id":"prov/ok","name":null,"input":1.0,"output":2.0}
            ]}"#,
        );
        let (p, warnings) = Pricing::load(None, Some(&snap), None);
        assert!(p.lookup("ok").is_some());
        assert!(p.lookup("neg").is_none(), "非法 base 不得以任何形式恢复");
        assert!(
            warnings.iter().any(|w| w.contains("prov/neg")),
            "{warnings:?}"
        );
        // 合法候选正常择价；无合法候选时保持未计价
        let est = p.estimate("ok", &counts(1_000_000, 0, 0, 0), at()).unwrap();
        assert_eq!(est.cost, dec("1"));
        assert!(p.estimate("neg", &counts(1, 0, 0, 0), at()).is_none());
        std::fs::remove_dir_all(&dir).ok();
    }

    // R06 冷启动索引回归已迁至 tests/pricing_index_restart.rs（F07），
    // 理由同 R01：进程内缓存使磁盘篡改在同进程测试中不可观测。

    #[test]
    fn test_invalid_schedule_rate_rejects_candidate() {
        // F04：外置时间价非法（nan/inf/-inf/负）→ 拒绝**整条候选**，不得
        // 把非法规则丢弃后按基础价 $2 完整计费；合法兄弟候选继续参与。
        let period_bad = |v: &str| {
            format!(
                r#"
[[model]]
prefix = "bad/sched"
input = 2.0
output = 3.0
[[model.schedule]]
label = "peak"
timezone = "UTC"
[[model.schedule.period]]
start_time = "00:00"
end_time = "23:59"
input = {v}
"#
            )
        };
        for v in ["nan", "inf", "-inf", "-1.0"] {
            let (p, warnings) = external_entry(&period_bad(v));
            assert!(
                p.lookup("sched").is_none(),
                "时间规则 input={v} 必须拒绝整条候选，不得回基础价 $2"
            );
            assert!(
                warnings
                    .iter()
                    .any(|w| w.contains("bad/sched") && w.contains("非法")),
                "须有定位告警: {warnings:?}"
            );
        }
        // 规则级价格与规则分段同口径：任一显式数值非法 → 整条拒绝
        let schedule_level = r#"
[[model]]
prefix = "bad/sched"
input = 2.0
[[model.schedule]]
label = "peak"
timezone = "UTC"
input = nan
[[model.schedule.period]]
start_time = "00:00"
end_time = "23:59"
input = 1.0
"#;
        let schedule_segment_level = r#"
[[model]]
prefix = "bad/sched"
input = 2.0
[[model.schedule]]
label = "peak"
timezone = "UTC"
[[model.schedule.period]]
start_time = "00:00"
end_time = "23:59"
input = 1.0
[[model.schedule.segment]]
min_tokens = 1000
input = -3.0
"#;
        for body in [schedule_level, schedule_segment_level] {
            let (p, _) = external_entry(body);
            assert!(p.lookup("sched").is_none(), "{body}");
        }
        // 同一文件中的合法兄弟候选不受影响
        let (p, _) = external_entry(&format!(
            "{}\n[[model]]\nprefix = \"ok/m\"\ninput = 1.0\n",
            period_bad("nan")
        ));
        assert!(p.lookup("sched").is_none());
        assert!(p.lookup("m").is_some());
    }

    #[test]
    fn test_finite_rate_does_not_overflow_intermediate_cost() {
        let pricing = |name: &str, rate: Decimal| {
            pricing_with_plan(
                name,
                PricePlan {
                    base: PriceRates {
                        cache_write_tiers: None,
                        input: RateSpec::Fixed(rate),
                        ..Default::default()
                    },
                    ..Default::default()
                },
            )
        };
        let p = pricing("solo/big", dec("1e308"));
        for (tokens, cost) in [(1_000_000, "1e308"), (2_000_000, "2e308")] {
            let est = p.estimate("big", &counts(tokens, 0, 0, 0), at()).unwrap();
            assert!(est.complete);
            let expected = Decimal::parse_stored(cost).unwrap();
            assert_eq!(est.cost, expected);
            assert_eq!(est.lines[0].subtotal, expected);
            assert!(!est.lines[0].overflow);
        }

        // Exercise the actual Decimal output bound, well beyond the float limit.
        let rate = Decimal::parse_stored("5e1000").unwrap();
        let p = pricing("solo/big", rate.clone());
        let est = p
            .estimate("big", &counts(2_000_000, 0, 0, 0), at())
            .unwrap();
        assert!(!est.complete);
        assert_eq!(est.cost, Decimal::ZERO);
        assert_eq!(est.unknown.input, 2_000_000);
        let line = &est.lines[0];
        assert!(line.overflow);
        assert_eq!(line.unit_price, Some(rate));
        assert!(!line.priced);
        assert_eq!(line.subtotal, Decimal::ZERO);
    }

    #[test]
    fn test_pricing_corrupt_snapshot_warns() {
        let dir =
            std::env::temp_dir().join(format!("tokenscope-m5-snapbad-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        let snapshot = write(&dir, "pricing-openrouter.json", "not json");
        let (p, warnings) = Pricing::load(None, None, Some(&snapshot));
        assert_eq!(p.openrouter_count(), 0);
        assert_eq!(warnings.len(), 1);
        assert!(warnings[0].contains("OpenRouter"));
        std::fs::remove_dir_all(&dir).ok();
    }
}
