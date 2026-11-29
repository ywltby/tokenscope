//! 聚合层：把事件按日（Asia/Shanghai 自然日）/ 模型 / 项目分组并计价。
//! 层间契约：只依赖 model 与 pricing，不触碰任何 source 内部类型。

use std::collections::BTreeMap;

use jiff::tz::TimeZone;
use serde::Serialize;

use crate::model::{
    AgentKind, BigTokenCounts, TokenCounts, UNKNOWN_MODEL, UNKNOWN_PROJECT, UsageEvent,
};
use crate::pricing::Pricing;

/// MP04：聚合中间态——分组累计 + 该组原始模型名的稳定代表写法。
#[derive(Default)]
struct GroupAccum {
    group: Group,
    representative: Option<String>,
    antigravity_unknown: bool,
    /// v0.9.2（第四轮复核）：本组是否有**实际使用中的 token 获得估算覆盖**。
    /// 不能用「找到候选」（`estimate.is_some()`）代替：候选可能只提供未使用
    /// 分项的单价，全部实际用量仍在 unknown。也不能用「金额非零」：零元
    /// 费率覆盖实际用量时金额为 0 但依据存在。来源费用是独立通道，不置位
    /// 本字段（`source_cost_usd.is_some()` 单独判定）。
    has_estimated_cost: bool,
}

/// MP04：Model 维度的展示名——优先可信 models.dev 模型名（按完整等价 ID
/// 命中且与条目顺序无关），其次该组原始模型名的稳定代表，绝不展示压缩后的
/// 身份键（`claudeopus55` 这类写法只用于筛选与下钻匹配）。
/// v0.9.4：下钻日汇总行复用同一展示名规则（聚合行与汇总行名称一致）。
/// 组内原始型号自身有随包规范名时优先于统计分组键，避免同末段渠道借错型号。
pub(crate) fn model_label(key: &str, representative: Option<&str>, pricing: &Pricing) -> String {
    // 已核实的 Hy3 组即使只含免费档贡献、或目录离线，也显示基础型号。
    if key == "tencent/hy3" {
        return "Hy3".into();
    }
    let rep = representative.unwrap_or(key);
    pricing
        .own_catalog_name_for(key)
        .or_else(|| pricing.own_catalog_name_for_group(key))
        .or_else(|| pricing.own_catalog_name_for(rep))
        .or_else(|| pricing.display_name_for(key))
        .or_else(|| pricing.display_name_for(rep))
        .unwrap_or_else(|| rep.to_string())
}

/// 时区解析（M6）：显式传入 > 本机系统（`--tz local`）> 默认 Asia/Shanghai。
/// 存储层永远持有 UTC（见 cache.rs），全链路只在此解析一次。
pub fn resolve_tz(explicit: Option<&str>) -> anyhow::Result<(TimeZone, String)> {
    let label = |tz: &TimeZone, fallback: &str| -> String {
        tz.iana_name().unwrap_or(fallback).to_string()
    };
    match explicit {
        Some(name) if name.eq_ignore_ascii_case("local") => {
            let tz = TimeZone::system();
            Ok((tz.clone(), label(&tz, "local")))
        }
        Some(name) => {
            let tz = TimeZone::get(name).map_err(|e| anyhow::anyhow!("未知时区 {name:?}: {e}"))?;
            Ok((tz, name.to_string()))
        }
        None => {
            let tz = TimeZone::get("Asia/Shanghai").expect("仓库默认时区常量且合法");
            Ok((tz, "Asia/Shanghai".to_string()))
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub enum GroupBy {
    #[default]
    Day,
    Model,
    Project,
    Agent,
}

impl GroupBy {
    pub fn as_str(self) -> &'static str {
        match self {
            GroupBy::Day => "day",
            GroupBy::Model => "model",
            GroupBy::Project => "project",
            GroupBy::Agent => "agent",
        }
    }

    /// 表格首列标题。
    pub fn label(self) -> &'static str {
        match self {
            GroupBy::Day => "日期",
            GroupBy::Model => "模型",
            GroupBy::Project => "项目",
            GroupBy::Agent => "应用",
        }
    }
}

/// 一个分组的累计：requests / token 四类 / 已计价费用 / 无价格模型的 token（不变量 5：
/// 未收录模型的用量单独可见，费用只含已计价部分，不得按 0 静默吞掉）。
/// `agents` 仅在多 agent 数据时填充（单 agent 报告保持 M1 输出不变）。
#[derive(Debug, Default, Clone, Serialize)]
pub struct Group {
    pub key: String,
    /// C2：展示名（Project 维度 = 路径末段；其他维度 None，展示用 key）。
    #[serde(skip_serializing_if = "Option::is_none")]
    pub label: Option<String>,
    pub requests: u64,
    pub tokens: BigTokenCounts,
    pub cost_usd: f64,
    pub unknown_pricing: bool,
    /// N18：本组含「事件缺写入分档、按合并价估算」的请求——独立于
    /// `unknown_pricing`（后者只表示真有未计价 token）。UI 必须分开披露。
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub cache_write_split_estimated: bool,
    /// T3（2026-11-13）：本组含「线上来源缺缓存价、按 0 估算」的请求——
    /// 金额已按 0 计入、没有未计价 token，但不是完整官方价格（独立披露）。
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub cache_price_zero_estimated: bool,
    pub unknown_tokens: BigTokenCounts,
    /// H06：本组未知费用的**原因**（如 `rollup_only` = 该组含只有日粒度的历史，
    /// 不能按当前档位/峰谷重估）。缺价（模型未收录）时为 None，两者的处置同为
    /// "计入未知 token"，但原因不同，界面必须区分。
    #[serde(skip_serializing_if = "Option::is_none")]
    pub unknown_reason: Option<&'static str>,
    /// v0.9.2（2026-11-15）：费用列的**单一显示金额**——互不重叠贡献的合计
    /// （请求估算 + 可估算日汇总 + 采用汇总的来源记录费用），未舍入原值相加、
    /// 前端只做一次格式化。一行只显示这一个金额；构成（请求估算/来源费用/
    /// 汇总估算/缺失依据）全部进悬浮详情，不再常驻展示。`None` = 组内完全
    /// 没有费用依据（纯未定价组，显示未知）。
    #[serde(skip_serializing_if = "Option::is_none")]
    pub total_cost_usd: Option<f64>,
    /// v0.9.2（第四轮复核）：本组有**实际使用中的 token 获得估算覆盖**——
    /// 与金额是否为零无关（零元费率覆盖实际用量 = true），也与「找到候选」
    /// 无关（全部实际用量缺价 = false）。前端悬浮详情用它判断是否展示
    /// 估算构成，不靠 `cost_usd !== 0` 猜测。来源费用走
    /// `source_cost_usd`，不置位本字段。
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub has_estimated_cost: bool,
    /// v0.9.2：主金额之外**仍有**真实费用缺失（未知 token > 0）——费用列
    /// 只保留短标记 `†`，具体缺项进悬浮详情。`false` = 金额即全部费用。
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub cost_partially_unknown: bool,
    /// T2（2026-11-13）：本组含**来源选择最终采用**的日汇总时，这些汇总行
    /// 携带的 CCS 来源记录费用之和（受检累计；`None` = 组内没有任何带来源
    /// 费用的汇总贡献）。这是来源记录值，不是 TokenScope 请求级估算，
    /// 也不是实际账单——前端必须单独披露，不得与主估算 `cost_usd` 混同。
    /// 缺失（来源未提供费用）时如实按无来源费用处理，不按 0 冒充。
    #[serde(skip_serializing_if = "Option::is_none")]
    pub source_cost_usd: Option<f64>,
    /// v0.9.1 缺陷 C（2026-11-14）：本组费用的**构成**——把「没有请求级
    /// 估算」「来源已提供费用」「模型真正缺价」三件事分开。
    ///
    /// - `Some("rollup_only")`：组内全部用量来自**最终采用的日汇总**（没有
    ///   任何请求级明细贡献）。有来源费用时前端以来源值作为该行费用读数
    ///   （配「来源记录」标识），不再并列「未知†」；
    /// - `Some("mixed")`：请求明细与日汇总并存（B 类桶 + 快照后明细等）。
    ///   估算读数与来源费用分别标明，不静默混合；
    /// - `None`：纯明细组（含真缺价）——展示与既有语义完全一致。serde 跳过
    ///   序列化，旧 IPC 消费方与旧快照读到的 JSON 逐字节不变。
    ///
    /// 本字段只描述构成，不改变 `unknown_pricing` / `unknown_tokens` /
    /// `unknown_reason` 的任何语义：真缺价仍如实披露（规则 5，不靠清零
    /// unknown 掩盖）。
    #[serde(skip_serializing_if = "Option::is_none")]
    pub cost_detail: Option<&'static str>,
    /// 8.2（2026-11-14 第二轮复核）：**来源费用的覆盖完整性**——区分「已知
    /// 来源费用合计」（`source_cost_usd`）与「是否覆盖全部采用的日汇总」。
    ///
    /// - `Some("full")`：组内**全部**采用的汇总都提供费用（含全部显式 0）；
    /// - `Some("partial")`：部分提供、部分缺失——已知金额照常累计，展示层
    ///   必须标「部分来源费用」，不得表现为完整费用；
    /// - `Some("absent")`：全部缺失——`source_cost_usd` 为 None，展示层
    ///   显示「来源未提供费用」（不宣称模型没有价格）；
    /// - `None`：组内没有采用的日汇总（纯明细组），不序列化输出。
    ///
    /// 显式 0 属于**已提供**费用，与 NULL 严格区分。覆盖只统计最终采用的
    /// 汇总（本函数只被采用桶调用，A/C 类排除的汇总不参与）。
    #[serde(skip_serializing_if = "Option::is_none")]
    pub source_cost_state: Option<&'static str>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub agents: Vec<&'static str>,
}

/// H06：日汇总贡献——只有日粒度的历史（CCS 归并后的快照）。
///
/// 不伪造成请求事件：没有逐请求时间、会话与 cwd，也没有 prompt 规模，无法按
/// 当前上下文档位与峰谷规则重估费用。聚合时它的四桶计入「未知 token」，原因
/// 标注为「历史数据只有汇总」；来源费用只作为来源值保存，不进入主估算。
#[derive(Debug, Clone, PartialEq)]
pub struct RollupContribution {
    /// 来源统计日（来源时区的自然日）。
    pub day: String,
    /// 来源统计时区标识（用于时区不匹配判定）。
    pub source_tz: String,
    pub app: AgentKind,
    /// 原始模型名（分组时按等价身份归一）。
    pub model: String,
    pub tokens: TokenCounts,
    pub requests: u64,
    /// 来源费用（CCS 记录值，仅作来源证据）。
    pub source_cost_usd: Option<f64>,
    /// 逻辑来源标识。
    pub source: String,
}

/// 桶覆盖诊断（进入报告，供界面解释"为什么这部分费用是未知的"）。
///
/// 字段保持**蛇形**命名：与 `SummaryReport`/`EventRow` 等既有 IPC 载荷一致，
/// 前端类型逐字段对应（早期误加 camelCase 改名会让前端读到 undefined，
/// 时区提示因此整段消失）。
#[derive(Debug, Default, Clone, PartialEq, Serialize)]
pub struct RollupCoverage {
    /// 按**请求明细**统计的桶数（A 类 + C 类）。
    pub detail_buckets: u64,
    /// 改用日汇总的桶数（桶内没有明细）。
    pub rollup_buckets: u64,
    /// B 类：快照内明细逐项小于汇总、已按日汇总补足被清理历史的桶数
    /// （明细仍可查看，但不重复计入总量；快照之后新增的请求独立计入）。
    #[serde(default)]
    pub covered_buckets: u64,
    /// 上述被汇总替代的明细 token（已计入统计的是汇总值；这些只是明细侧的
    /// 观察量，用于向用户解释"明细看到了多少、为什么总量更大"）。
    #[serde(default)]
    pub covered_detail_tokens: BigTokenCounts,
    /// C 类：请求数与四桶方向**交叉**，既不能用明细逐项覆盖汇总、也不能用
    /// 汇总吸收明细的桶数。这些桶按请求明细统计、汇总不叠加，不做逐字段取
    /// 最大或捏造差额；诊断走本结构的独立字段，不进入 `SummaryReport.warnings`
    /// （采集警告计数）。字段沿用旧名以兼容既有 IPC 契约与回归断言。
    pub unresolved_buckets: u64,
    /// 上述交叉冲突桶中汇总侧的四桶合计（仅作对账规模，不表示"丢失了这么多
    /// token"——两侧不是可以相加的同量数据）。
    pub unresolved_covered_tokens: BigTokenCounts,
    /// A 类：快照范围内明细逐项覆盖汇总（含完全相等），已按请求明细统计、
    /// 汇总不叠加的桶数。这是**统计来源选择**，不声称两侧请求集合已被证明
    /// 完全相同；正常路径不产生告警，依据由界面放在可展开的统计说明里。
    #[serde(default)]
    pub detail_selected_buckets: u64,
    /// C 类交叉冲突的明确类型（稳定键，去重后排序）：`crossed_token_buckets`
    /// = 四桶方向有交叉；`opposed_requests_tokens` = 请求数与用量方向相反。
    /// 供界面独立显示，不混入采集警告计数。
    #[serde(default)]
    pub conflict_kinds: Vec<String>,
    /// 查询时区与来源日时区不一致时的提示（不为 None 时，日汇总只在不按日
    /// 筛选/分组的查询里计入；按日视图需要切回来源时区或只看请求明细）。
    #[serde(skip_serializing_if = "Option::is_none")]
    pub timezone_mismatch: Option<String>,
    /// U01：时刻范围（滚动 24h / 自定义到分钟）不选取任何日汇总桶——所涉
    /// 自然日**确有**日汇总时为 true，界面据此提示"当前范围只统计请求明细"。
    /// 只在确有日汇总时为 true：没有日粒度历史就不提示。界面文案由前端写。
    #[serde(default)]
    pub rollups_excluded_for_instant_range: bool,
    /// 2026-11-05（第三轮）：同桶汇总来自不同时刻导入的多批快照时的披露。
    ///
    /// 覆盖边界只能取**最早**的来源快照时刻（晚于它的明细不可能全在最早那份
    /// 快照里）；落在两批之间的明细已按明细计入，可能与较晚批次的汇总重复。
    /// 数据上无法区分，只能如实披露（`None` = 没有这种桶）。
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub multi_batch_boundary: Option<String>,
    /// 2026-11-05（第四轮）：日汇总**没有可核对的来源快照时刻**时的披露——
    /// 旧版批次（`import_revision = 1`，批次时间是读取结束后生成的），或该行
    /// 没有导入批次关联（v1 迁移 / 早期导入遗留）。
    ///
    /// 这类批次的时间不能代表来源快照建立时刻，也无法事后判定；统计上按整桶
    /// 信任口径处理（不拿旧时间做边界、不猜造历史），并如实说明可能少算。
    /// 2026-11-07：重导内容完全相同的快照**不**为该行补写批次——重读同一数值
    /// 不能证明快照在本次读取时建立，披露必须保留。
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub legacy_boundary: Option<String>,
}

#[derive(Debug, Serialize)]
pub struct Aggregated {
    pub by: &'static str,
    pub groups: Vec<Group>,
    pub totals: Group,
}

/// SF08：聚合算术全部受检——单事件更新先在临时值上全部成功再提交；
/// 多个各自合法的事件累计溢出/金额非有限时返回明确错误（不回绕、
/// 不饱和、不跳过"最后一个"制造不确定统计）。
///
/// MP04：Model 维度的分组键是**模型等价身份**（`mode_identity` 规则），
/// `claude-opus-5-5` / `claude-opus-5.5` 等写法合并为同一组；`Group.label`
/// 优先取可信 models.dev 模型名，否则退回该组原始模型名的稳定代表写法
///（字典序最小，与事件顺序无关）。下钻仍按同一身份规则匹配。
pub fn aggregate(
    events: &[UsageEvent],
    by: GroupBy,
    tz: &TimeZone,
    pricing: &Pricing,
) -> anyhow::Result<Aggregated> {
    aggregate_with_rollups(events, &[], by, tz, pricing)
}

/// 汇总聚合（H06 起支持日汇总贡献）。
///
/// `rollups` 是**只有日粒度**的历史贡献（见 [`RollupContribution`]）：它们的
/// 四桶直接计入分组与总计，但整体计入「未知 token」并标注原因，绝不按当前
/// 价格/档位重估，也不与请求明细相加成"剩余请求"。
pub fn aggregate_with_rollups(
    events: &[UsageEvent],
    rollups: &[RollupContribution],
    by: GroupBy,
    tz: &TimeZone,
    pricing: &Pricing,
) -> anyhow::Result<Aggregated> {
    let mut state = AggregateState::new(by, tz.clone());
    for e in events {
        state.push_event(e, pricing)?;
    }
    for r in rollups {
        state.push_rollup(r, pricing)?;
    }
    state.finish(pricing)
}

/// B 类桶（日汇总补足明细）：`来源时区 → {(日, 应用, 等价模型) → 覆盖起点}`。
///
/// 只含 `report::select_rollup_contributions` 判为 B 的桶；A/C 类不在此列，
/// 因此它们的明细一条都不会被跳过。`Some(since)` 表示事件时间不晚于来源快照
/// 建立时刻的明细视为已含于汇总；`None` 表示该桶没有可核对的快照时刻
/// （旧库迁移遗留），整桶明细都按"可能已含于汇总"处理。跳过按时间边界，
/// 不看 `ccs_request` 来源标记。
type CoveredDetailMap = std::collections::HashMap<
    String,
    std::collections::HashMap<(String, String, String), Option<jiff::Timestamp>>,
>;

/// 增量聚合状态（H07）：事件与日汇总贡献**逐条喂入**，内存只随**分组数**
/// 增长（不随事件数）——冻结查询因此可以流式汇总整份历史，不必先把所有事件
/// 物化进内存。
pub struct AggregateState {
    by: GroupBy,
    tz: TimeZone,
    map: BTreeMap<String, GroupAccum>,
    /// 出现过的来源应用（只有多应用数据才在分组里标注 agents）。
    agent_seen: Vec<&'static str>,
    /// 2026-11-05：已被日汇总替代的明细桶。命中且不晚于覆盖起点的事件已计入
    /// 汇总，聚合时跳过以避免重复；起点之后的请求照常计入。
    covered: Option<CoveredDetailMap>,
}

impl AggregateState {
    pub fn new(by: GroupBy, tz: TimeZone) -> Self {
        Self {
            by,
            tz,
            map: BTreeMap::new(),
            agent_seen: Vec::new(),
            covered: None,
        }
    }

    /// 标记"明细已由日汇总替代"的桶（查询入口按覆盖判定结果一次性设置）。
    ///
    /// 这些桶里快照范围内的明细已经在汇总值中，不能重复累计；明细视图仍照常
    /// 展示这些请求，只是不进入总量。
    pub fn set_covered_detail(&mut self, buckets: &[crate::report::CoveredBucket]) {
        if buckets.is_empty() {
            return;
        }
        let mut map: CoveredDetailMap = std::collections::HashMap::new();
        for b in buckets {
            map.entry(b.source_tz.clone()).or_default().insert(
                (
                    b.day.clone(),
                    b.app.as_str().to_string(),
                    b.model_identity.clone(),
                ),
                b.since,
            );
        }
        self.covered = Some(map);
    }

    /// 该事件是否已计入日汇总（同桶、且不晚于覆盖起点；起点缺失视为整桶覆盖）。
    /// `identity` = 事件的规范模型身份（v0.9.4：与桶键同一归一规则）。
    fn covered_by_rollup(&self, e: &EventView<'_>, identity: &str) -> bool {
        let Some(map) = &self.covered else {
            return false;
        };
        for (tz_name, buckets) in map {
            let Ok(tz) = TimeZone::get(tz_name) else {
                continue;
            };
            let day = e.ts.to_zoned(tz).date().to_string();
            if let Some(since) =
                buckets.get(&(day, e.agent.as_str().to_string(), identity.to_string()))
            {
                return since.is_none_or(|at| e.ts <= at);
            }
        }
        false
    }

    /// 喂入一条明细事件：落在已覆盖桶且不晚于覆盖起点的事件已计入日汇总，
    /// 跳过以避免重复（明细视图不受影响）；起点之后的请求照常计入。
    pub fn push_event(&mut self, e: &UsageEvent, pricing: &Pricing) -> anyhow::Result<()> {
        let view = EventView::from_usage(e);
        self.push_view(&view, pricing)
    }

    /// 喂入库内事件（查询汇总热路径）：直接借用库字段，不构造带多份
    /// `String` 的 `UsageEvent`；聚合与计价口径与 [`Self::push_event`] 相同。
    pub(crate) fn push_stored_event(
        &mut self,
        e: &crate::history::SummaryEvent,
        pricing: &Pricing,
    ) -> anyhow::Result<()> {
        let view = EventView::from_stored(e);
        self.push_view(&view, pricing)
    }

    fn push_view(&mut self, e: &EventView<'_>, pricing: &Pricing) -> anyhow::Result<()> {
        // 覆盖是取证规则：不能用更宽的统计展示键跳过原生请求。
        if self.covered.is_some()
            && self.covered_by_rollup(e, &pricing.canonical_identity_key(e.model))
        {
            return Ok(());
        }
        let model_key = (self.by == GroupBy::Model).then(|| pricing.model_stats_key(e.model));
        if !self.agent_seen.contains(&e.agent.as_str()) {
            self.agent_seen.push(e.agent.as_str());
        }
        push_event_into(
            &mut self.map,
            self.by,
            &self.tz,
            e,
            pricing,
            model_key.as_deref(),
        )
    }

    /// 喂入一条日汇总贡献。
    pub fn push_rollup(&mut self, r: &RollupContribution, pricing: &Pricing) -> anyhow::Result<()> {
        if !self.agent_seen.contains(&r.app.as_str()) {
            self.agent_seen.push(r.app.as_str());
        }
        push_rollup_into(&mut self.map, self.by, r, pricing)
    }
}

/// 聚合所需的最小事件视图：借用查询热路径中的库字段，避免逐事件克隆
/// 模型/项目/会话字符串；计价仍收到完整的四桶与分项。
struct EventView<'a> {
    ts: jiff::Timestamp,
    agent: AgentKind,
    model: &'a str,
    project: &'a str,
    tokens: crate::model::TokenCounts,
}

impl<'a> EventView<'a> {
    fn from_usage(e: &'a UsageEvent) -> Self {
        Self {
            ts: e.ts,
            agent: e.agent,
            model: &e.model,
            project: &e.project,
            tokens: crate::model::TokenCounts::from_event(e),
        }
    }

    fn from_stored(e: &'a crate::history::SummaryEvent) -> Self {
        Self {
            ts: e.ts,
            agent: e.app,
            model: &e.model_raw,
            project: e.project_key.as_deref().unwrap_or(UNKNOWN_PROJECT),
            tokens: e.tokens,
        }
    }
}

/// 单条事件的合并逻辑（切片路径与流式路径共用同一实现）。
fn push_event_into(
    map: &mut BTreeMap<String, GroupAccum>,
    by: GroupBy,
    tz: &TimeZone,
    e: &EventView<'_>,
    pricing: &Pricing,
    model_key: Option<&str>,
) -> anyhow::Result<()> {
    // 逐条喂入时不知道最终是否多应用：先如实记录，`finish` 再按需清空
    //（与切片路径“单 agent 报告不填 agents”的输出完全一致）。
    const RECORD_AGENTS: bool = true;
    {
        let key = match by {
            GroupBy::Day => e.ts.to_zoned(tz.clone()).date().to_string(),
            GroupBy::Model => model_key
                .expect("Model 维度由 push_view 提供规范身份")
                .to_string(),
            GroupBy::Project => e.project.to_string(),
            GroupBy::Agent => e.agent.as_str().to_string(),
        };
        let key_err = key.clone();
        let acc = map.entry(key.clone()).or_insert_with(|| GroupAccum {
            group: Group {
                label: None,
                key,
                ..Group::default()
            },
            representative: None,
            antigravity_unknown: false,
            has_estimated_cost: false,
        });
        // MP04：无可信展示名时的代表写法 = 该组原始模型名的最小字典序（稳定）。
        if by == GroupBy::Model && acc.representative.as_deref().is_none_or(|r| e.model < r) {
            acc.representative = Some(e.model.to_string());
        }
        let g = &mut acc.group;
        // 先完成所有可能失败的检查（请求数受检累加、费用有限性），全部通过后再统一提交；
        // token 聚合累计采用任意精度 BigTokenCounts，永不溢出。
        let new_requests = g
            .requests
            .checked_add(1)
            .ok_or_else(|| anyhow::anyhow!("分组 {} 的请求数累计超出可表示范围", key_err))?;
        let event_tokens = e.tokens;
        let mut new_cost = g.cost_usd;
        // 确定性计价只算一次（百万事件聚合下两次调用是纯浪费）；estimate
        // 不产生失败路径，求值先后不影响"临时值全部成功才提交"的纪律。
        let estimate = pricing.estimate_for_agent(e.agent, e.model, &event_tokens, e.ts);
        let unknown_delta = match &estimate {
            Some(est) => {
                new_cost += est.cost;
                if !new_cost.is_finite() {
                    anyhow::bail!("分组 {} 的费用累计出现非有限值", key_err);
                }
                // B3：部分计价（分项缺价格）不按 0——未知分项的 token 单列，
                // † 标记语义即"费用仅含已计价部分"。
                if !est.complete {
                    Some(est.unknown)
                } else {
                    None
                }
            }
            None => Some(event_tokens),
        };
        // 全部成功 → 提交（agents 追加不涉算术，随后执行）。
        acc.antigravity_unknown |= e.agent.is_unknown_model(e.model);
        // v0.9.2（第四轮复核）：只有**实际用量获得覆盖**才算费用依据；
        // 找到候选但全部实际 token 都缺价 → 仍是完全未定价。零元费率覆盖
        // 实际用量 → 金额 0 但有依据。
        if estimate
            .as_ref()
            .is_some_and(|est| est.covers_used_tokens(&event_tokens))
        {
            acc.has_estimated_cost = true;
        }
        g.requests = new_requests;
        g.tokens.add_counts(&event_tokens);
        if let Some(delta) = unknown_delta {
            g.unknown_tokens.add_counts(&delta);
        }
        g.cost_usd = new_cost;
        // v0.9.1 缺陷 C：请求明细贡献——占位 "detail"（不序列化，纯明细组
        // 输出与旧契约逐字节一致）；日汇总贡献到来时由它升级 mixed。
        if g.cost_detail.is_none() {
            g.cost_detail = Some("detail");
        }
        // unknown_pricing 是组内累积标记：只有**实际存在未计价 token** 或
        // 无价模型才置位。N18：「按合并价估算」虽然 complete=false，但
        // unknown token 为 0、金额来自真实单价，不得触发「含未计价 token」。
        // 后续完整计价的事件不得清掉已置位的标记。
        g.unknown_pricing = match &estimate {
            Some(est) => g.unknown_pricing || !est.unknown.is_zero(),
            None => true,
        };
        g.cache_write_split_estimated |= estimate
            .as_ref()
            .is_some_and(|est| est.cache_write_split_estimated);
        g.cache_price_zero_estimated |= estimate
            .as_ref()
            .is_some_and(|est| est.cache_price_zero_estimated);
        if RECORD_AGENTS && !g.agents.contains(&e.agent.as_str()) {
            g.agents.push(e.agent.as_str());
        }
    }
    Ok(())
}

/// v0.9.4：单条采用日汇总贡献的费用构成——聚合（[`push_rollup_into`]）与
/// 下钻日汇总行共用，保证两个视图金额逐项一致。
pub(crate) struct RollupCostParts {
    /// 估算部分金额（来源费用已提供时为 0——同一份用量只选一次依据）。
    pub cost_usd: f64,
    /// 实际产生用量且缺价的分项 token（来源费用已提供时为 0）。
    pub unknown_tokens: TokenCounts,
    /// 有实际使用中的 token 获得估算覆盖（含零元费率；来源费用不置位）。
    pub has_estimated_cost: bool,
    pub cache_write_split_estimated: bool,
    pub cache_price_zero_estimated: bool,
}

/// 补修三：日汇总贡献计价的实际调用次数——证明分页只为落到当前页的日行
/// 计价，且同一快照内复用已算结果（取走即清零，便于逐段断言）。
static ROLLUP_COST_CALLS: std::sync::atomic::AtomicU64 = std::sync::atomic::AtomicU64::new(0);

/// 测试专用（#[doc(hidden)]）：取走并清零日汇总计价调用计数。
#[doc(hidden)]
pub fn take_rollup_cost_calls_for_tests() -> u64 {
    ROLLUP_COST_CALLS.swap(0, std::sync::atomic::Ordering::SeqCst)
}

/// 费用覆盖逐条判定（v0.9.2，2026-11-15 用户更正旧规则）：
/// 1. 来源费用已提供（Some(v)，含 Some(0)）→ token 不进 unknown，费用走
///    来源通道，不叠加估算；
/// 2. 缺失费用 → `estimate_rollup` 按**可证明适用**的费率估算：分段档位
///    依赖缺失的单请求长度、时段价依赖缺失的请求时刻 → 受影响分项真实
///    未定价；始终生效的覆盖规则正常应用；完整估算计入金额，部分缺价只把
///    实际未获覆盖的分项 token 进 unknown；无候选才整体真实未定价；
/// 3. 不把一天 token 总量当单请求上下文，不默认基础档、不编造请求时刻/
///    分档/历史价格。来源统计日 + 来源时区用于排除该日不可能的星期规则。
pub(crate) fn rollup_cost_parts(r: &RollupContribution, pricing: &Pricing) -> RollupCostParts {
    ROLLUP_COST_CALLS.fetch_add(1, std::sync::atomic::Ordering::SeqCst);
    let mut parts = RollupCostParts {
        cost_usd: 0.0,
        unknown_tokens: TokenCounts::default(),
        has_estimated_cost: false,
        cache_write_split_estimated: false,
        cache_price_zero_estimated: false,
    };
    if r.source_cost_usd.is_some() {
        return parts;
    }
    let day = r.day.parse::<jiff::civil::Date>().ok();
    let source_tz = jiff::tz::TimeZone::get(&r.source_tz).ok();
    let estimate = pricing.estimate_rollup(&r.model, &r.tokens, day, source_tz.as_ref());
    if estimate
        .as_ref()
        .is_some_and(|est| est.covers_used_tokens(&r.tokens))
    {
        parts.has_estimated_cost = true;
    }
    match estimate {
        Some(est) => {
            parts.cost_usd = est.cost;
            if !est.complete {
                parts.unknown_tokens = est.unknown;
            }
            parts.cache_write_split_estimated = est.cache_write_split_estimated;
            parts.cache_price_zero_estimated = est.cache_price_zero_estimated;
        }
        None => parts.unknown_tokens = r.tokens,
    }
    parts
}

/// 喂入一条日汇总贡献（H06）：只有日粒度的历史不能按请求级重估——
/// v0.9.2 起**费用覆盖逐条判定**（见函数内注释）：来源费用已提供的汇总
/// token 不进 unknown；缺失费用按**可证明适用的费率**估算
/// （[`Pricing::estimate_rollup`]）：分段档位/时段价依赖缺失的请求长度/
/// 时刻时，受影响分项保持真实未定价；始终生效的覆盖规则正常应用，不默认
/// 基础档也不编造请求时刻；无候选才整体真实未定价。
fn push_rollup_into(
    map: &mut BTreeMap<String, GroupAccum>,
    by: GroupBy,
    r: &RollupContribution,
    pricing: &Pricing,
) -> anyhow::Result<()> {
    const RECORD_AGENTS: bool = true;
    {
        let key = match by {
            GroupBy::Day => r.day.clone(),
            GroupBy::Model => pricing.model_stats_key(&r.model),
            // 日汇总没有 cwd/project：与明细侧同一约定，保持「未知」。
            GroupBy::Project => UNKNOWN_PROJECT.to_string(),
            GroupBy::Agent => r.app.as_str().to_string(),
        };
        let key_err = key.clone();
        let acc = map.entry(key.clone()).or_insert_with(|| GroupAccum {
            group: Group {
                label: None,
                key,
                ..Group::default()
            },
            representative: None,
            antigravity_unknown: false,
            has_estimated_cost: false,
        });
        if by == GroupBy::Model
            && acc
                .representative
                .as_deref()
                .is_none_or(|rep| r.model.as_str() < rep)
        {
            acc.representative = Some(r.model.clone());
        }
        let g = &mut acc.group;
        let new_requests = g
            .requests
            .checked_add(r.requests)
            .ok_or_else(|| anyhow::anyhow!("分组 {key_err} 的请求数累计超出可表示范围"))?;
        // v0.9.2（2026-11-15，用户更正旧规则）：费用覆盖逐条判定——规则见
        // [`rollup_cost_parts`]。聚合与下钻日汇总行共用同一函数，两个视图的
        // 金额/未知 token/估算标记逐项一致（v0.9.4）。
        let parts = rollup_cost_parts(r, pricing);
        let new_cost = g.cost_usd + parts.cost_usd;
        if !new_cost.is_finite() {
            anyhow::bail!("分组 {key_err} 的费用累计出现非有限值");
        }
        let new_source_cost = if let Some(cost) = r.source_cost_usd {
            if !cost.is_finite() {
                anyhow::bail!("分组 {key_err} 的来源费用出现非有限值");
            }
            let summed = g.source_cost_usd.unwrap_or(0.0) + cost;
            if !summed.is_finite() {
                anyhow::bail!("分组 {key_err} 的来源费用累计出现非有限值");
            }
            Some(summed)
        } else {
            g.source_cost_usd
        };
        g.requests = new_requests;
        g.tokens.add_counts(&r.tokens);
        acc.has_estimated_cost |= parts.has_estimated_cost;
        g.cost_usd = new_cost;
        g.unknown_tokens.add_counts(&parts.unknown_tokens);
        g.cache_write_split_estimated |= parts.cache_write_split_estimated;
        g.cache_price_zero_estimated |= parts.cache_price_zero_estimated;
        // unknown_pricing 只在实际存在未获费用覆盖的 token 时置位；纯明细
        // 的缺价由 push_event_into 置位。这里按本组 unknown 是否非零判定。
        if !g.unknown_tokens.is_zero() {
            g.unknown_pricing = true;
            if g.unknown_reason.is_none() {
                g.unknown_reason = Some("rollup_only");
            }
        }
        // v0.9.1 缺陷 C：费用构成——本组含最终采用的日汇总贡献。明细先喂
        // （占位 "detail"）、汇总后喂：已有明细 → 升级 mixed（B 类桶 =
        // 明细 + 汇总并存）；纯汇总组 → rollup_only（数据粒度披露，不等同
        // 缺价——费用覆盖判定见上）。
        g.cost_detail = Some(match g.cost_detail {
            Some("mixed") | Some("rollup_only") => g.cost_detail.unwrap(),
            // Some("detail") = 之前只有明细 → 明细 + 汇总并存（B 类桶）
            Some(_) => "mixed",
            // None = 之前没有明细贡献 → 纯汇总组
            None => "rollup_only",
        });
        // T2（2026-11-13）：只对来源选择**最终采用**的汇总贡献累计来源记录
        // 费用（本函数只被 rollup_only 桶与 B 类桶调用——A/C 类明细优先，
        // 汇总不进入聚合，因此不会重复计入）。来源费用是来源记录值，与主
        // 估算 `cost_usd` 分开保存；受检累加，非法值（非有限）明确报错。
        // 8.2（第二轮复核）：同步追踪**覆盖完整性**——每条采用的汇总都必然
        // 是"已提供"或"缺失"之一；部分缺失时状态升为 partial，前端不得把
        // 已知金额当完整费用展示。显式 0（Some(0.0)）属于已提供，与 NULL
        // 严格区分。
        let provided = r.source_cost_usd.is_some();
        g.source_cost_state = Some(match (g.source_cost_state, provided) {
            // 组内已有缺失记录，本条仍未提供 → 保持 absent 语义下的 partial 合成
            (Some("partial"), _) => "partial",
            (Some("full"), true) => "full",
            (Some("full"), false) | (Some("absent"), true) => "partial",
            (Some("absent"), false) => "absent",
            (None, true) => "full",
            (None, false) => "absent",
            // 防御性兜底：未来若引入新的状态值，按 partial 保守处理（宁可
            // 多披露不可漏披露），不 panic。
            (Some(_), _) => "partial",
        });
        g.source_cost_usd = new_source_cost;
        if RECORD_AGENTS && !g.agents.contains(&r.app.as_str()) {
            g.agents.push(r.app.as_str());
        }
    }
    Ok(())
}

impl AggregateState {
    /// 收口：生成分组展示名、总计，以及（仅在多应用数据时保留的）agents 标注。
    pub fn finish(self, pricing: &Pricing) -> anyhow::Result<Aggregated> {
        let multi_agent = self.agent_seen.len() > 1;
        let by = self.by;
        let map = self.map;
        // 其他维度的展示名生成器（Project = 路径末段；Day/Agent = None）。
        fn other_label(by: &GroupBy, key: &str) -> Option<String> {
            if *by != GroupBy::Project {
                return None;
            }
            Some(
                key.rsplit(['/', '\\'])
                    .find(|s| !s.is_empty())
                    .unwrap_or(key)
                    .to_string(),
            )
        }
        let mut groups: Vec<Group> = map
            .into_values()
            .map(|acc| {
                let mut g = acc.group;
                g.has_estimated_cost = acc.has_estimated_cost;
                g.label = match by {
                    GroupBy::Model if acc.antigravity_unknown => Some(UNKNOWN_MODEL.to_string()),
                    GroupBy::Model => {
                        Some(model_label(&g.key, acc.representative.as_deref(), pricing))
                    }
                    _ => other_label(&by, &g.key),
                };
                // v0.9.1 缺陷 C：内部占位 "detail" 的序列化清除**移到 totals
                // 归约之后**——第二轮复核（8.1）发现：明细与汇总分属不同分组
                // 时，先清除会丢失"该组有明细贡献"的事实，totals 被错标
                // rollup_only，请求估算金额在展示层被来源金额隐藏。归约期间
                // 保留占位参与构成合成（见下方 totals 循环），归约后再清。
                g
            })
            .collect();
        // 单应用数据不标注 agents（与 M1 起的输出保持一致）：喂入阶段如实记录，
        // 收口时按最终是否多应用决定保留。
        if !multi_agent {
            for g in &mut groups {
                g.agents.clear();
            }
        }
        // v0.9.2（第四轮复核）：费用列单一显示金额 + 部分缺失标记——逐组合并
        // （互不重叠贡献：估算 cost_usd + 采用汇总来源费用 source_cost_usd；
        // 未舍入原值相加，前端只格式化一次）。**判定按实际覆盖**：
        // `has_estimated_cost`（有使用中的 token 获得估算覆盖，含零元费率）
        // 或来源费用存在；「找到候选」和「金额非零」都不算依据。
        for g in &mut groups {
            g.total_cost_usd = match (g.has_estimated_cost, g.source_cost_usd) {
                (_, Some(src)) => {
                    let combined = g.cost_usd + src;
                    if !combined.is_finite() {
                        anyhow::bail!("分组 {} 的合并费用出现非有限值", g.key);
                    }
                    Some(combined)
                }
                (true, None) => Some(g.cost_usd),
                (false, None) => None,
            };
            g.cost_partially_unknown = !g.unknown_tokens.is_zero();
        }
        let mut totals = Group {
            key: "合计".to_string(),
            ..Group::default()
        };
        for g in &groups {
            totals.has_estimated_cost |= g.has_estimated_cost;
            totals.requests = totals
                .requests
                .checked_add(g.requests)
                .ok_or_else(|| anyhow::anyhow!("总计请求数累计超出可表示范围"))?;
            totals.tokens.add_big(&g.tokens);
            totals.cost_usd += g.cost_usd;
            if !totals.cost_usd.is_finite() {
                anyhow::bail!("总计费用累计出现非有限值");
            }
            // T2（2026-11-13）：来源费用与主估算同构受检累计；任一组携带
            // 来源费用时总计也必须如实呈现（None 组不贡献）。
            if let Some(cost) = g.source_cost_usd {
                let summed = totals.source_cost_usd.unwrap_or(0.0) + cost;
                if !summed.is_finite() {
                    anyhow::bail!("总计来源费用累计出现非有限值");
                }
                totals.source_cost_usd = Some(summed);
            }
            totals.unknown_pricing |= g.unknown_pricing;
            totals.cache_write_split_estimated |= g.cache_write_split_estimated;
            totals.cache_price_zero_estimated |= g.cache_price_zero_estimated;
            // v0.9.1 缺陷 C；8.1（第二轮复核）修订：费用构成聚合以**实际贡献
            // 构成**判定，与分组维度无关——内部占位 "detail"（该组有请求明细
            // 贡献）与 "rollup_only"（该组有采用汇总）跨组合成 mixed；
            // 判定不依赖金额是否 > 0（零用量/零费用请求仍是明细贡献）。
            // 全部为纯明细（"detail"）时保持 None（既有 JSON 兼容）。
            totals.cost_detail = match (totals.cost_detail, g.cost_detail) {
                (Some("mixed"), _) | (_, Some("mixed")) => Some("mixed"),
                // detail + detail = 仍是纯明细（保持占位，归约后清除）
                (Some("detail"), Some("detail")) => Some("detail"),
                (Some("rollup_only"), Some("detail")) | (Some("detail"), Some("rollup_only")) => {
                    Some("mixed")
                }
                (Some("rollup_only"), Some("rollup_only")) => Some("rollup_only"),
                (a, b) => a.or(b),
            };
            // 8.2（第二轮复核）：覆盖完整性聚合——任一组 partial → totals
            // partial；full 与 absent/parial 相遇 → partial（合计覆盖必然
            // 不完整）；全 absent → absent；全 full → full。
            totals.source_cost_state = match (totals.source_cost_state, g.source_cost_state) {
                (Some("partial"), _) | (_, Some("partial")) => Some("partial"),
                (Some("full"), Some("absent")) | (Some("absent"), Some("full")) => Some("partial"),
                (Some("absent"), Some("absent")) => Some("absent"),
                (Some("full"), Some("full")) => Some("full"),
                (a, b) => a.or(b),
            };
            if totals.unknown_reason.is_none() {
                totals.unknown_reason = g.unknown_reason;
            }
            totals.unknown_tokens.add_big(&g.unknown_tokens);
            for a in &g.agents {
                if !totals.agents.contains(a) {
                    totals.agents.push(a);
                }
            }
        }
        // 8.1（第二轮复核）：归约完成后清除内部占位——纯明细组保持既有 JSON
        // 兼容（None）；纯明细的 totals 同样清除。rollup_only / mixed 对外可见。
        for g in &mut groups {
            if g.cost_detail == Some("detail") {
                g.cost_detail = None;
            }
        }
        if totals.cost_detail == Some("detail") {
            totals.cost_detail = None;
        }
        // v0.9.2（第四轮复核）：totals 的单一显示金额与部分缺失标记（与分组
        // 行同规则——按实际覆盖判定，零元费率覆盖显示 $0.00，全部实际用量
        // 缺价显示 None）。
        totals.total_cost_usd = match (totals.has_estimated_cost, totals.source_cost_usd) {
            (_, Some(src)) => {
                let combined = totals.cost_usd + src;
                if !combined.is_finite() {
                    anyhow::bail!("总计合并费用出现非有限值");
                }
                Some(combined)
            }
            (true, None) => Some(totals.cost_usd),
            (false, None) => None,
        };
        totals.cost_partially_unknown = !totals.unknown_tokens.is_zero();
        groups.push(totals.clone());
        Ok(Aggregated {
            by: by.as_str(),
            groups,
            totals,
        })
    }
}

/// SF05：预设"近 N 天"的解析结果——统计时区下 `[起始自然日, 今天]` 的
/// 自然日闭区间（口径见 docs/stats-semantics.md §3.6）。
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct PresetRange {
    pub from: jiff::civil::Date,
    pub to: jiff::civil::Date,
}

/// 以注入的 as_of（统计时区）解析"近 N 天"：起始自然日到今天的**闭区间**，
/// 不含未来日期。days=0 按既有约定归一为 1；超大 days 使日期减法超界时
/// 返回可读错误，不 panic。纯函数：不读取系统时钟，today 由调用方注入
/// 一次（取代原 filter_days 的内部 now 读取）。
pub fn preset_days_range(as_of: &jiff::Zoned, days: u32) -> anyhow::Result<PresetRange> {
    let days = days.max(1);
    let today = as_of.date();
    // jiff Span 天数合法上限（±7304484 ≈ ±2 万年）；超过必然早于最小可表示
    // 日期，直接返回可读错误——Span::new().days() 对越界值会 panic，不能依赖
    // checked_sub 拦截。
    const MAX_SPAN_DAYS: i64 = 7_304_484;
    let back = i64::from(days) - 1;
    if back > MAX_SPAN_DAYS {
        anyhow::bail!("近 {days} 天的起始日期超出可表示范围");
    }
    let from = today
        .checked_sub(jiff::Span::new().days(back))
        .map_err(|e| anyhow::anyhow!("近 {days} 天的起始日期超出可表示范围（{e}）"))?;
    Ok(PresetRange { from, to: today })
}

/// 只保留预设区间 `[from, to]` 内的事件：统计时区落日界、闭区间、
/// 不含未来日期；每个事件只做一次时区转换（落日语义不变量）。
pub fn filter_preset_days(
    events: Vec<UsageEvent>,
    tz: &TimeZone,
    range: PresetRange,
) -> Vec<UsageEvent> {
    events
        .into_iter()
        .filter(|e| {
            let d = e.ts.to_zoned(tz.clone()).date();
            d >= range.from && d <= range.to
        })
        .collect()
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::model::AgentKind;

    fn tz() -> TimeZone {
        TimeZone::get("Asia/Shanghai").unwrap()
    }

    #[test]
    fn group_key_own_catalog_name_precedes_representative_name() {
        let (pricing, _) = Pricing::load(None, None, None);
        assert_eq!(
            model_label(
                "anthropic/claude-opus-4-8",
                Some("deepseek/deepseek-v4-flash"),
                &pricing,
            ),
            "Claude Opus 4.8"
        );
    }

    fn event(ts: &str, model: &str, input: u64, output: u64) -> UsageEvent {
        UsageEvent {
            ts: ts.parse().unwrap(),
            agent: AgentKind::ClaudeCode,
            model: model.into(),
            session_id: "s".into(),
            record_id: String::new(),
            claude_copy: None,
            codex_response: None,
            codex_legacy_origin: None,
            line: 0,
            source_path: String::new(),
            project: "proj-a".into(),
            session_initial_cwd: None,
            event_cwd: None,
            input_tokens: input,
            output_tokens: output,
            cache_write_tokens: 0,
            cache_read_tokens: 0,
            cache_write_5m: 0,
            cache_write_1h: 0,
            cache_write_split_known: false,
        }
    }

    #[test]
    fn test_daily_boundary() {
        // UTC 15:59:59 = 本地 23:59:59（同日）；UTC 16:00:00 = 本地次日 00:00:00。
        let events = [
            event("2026-07-17T15:59:59.000Z", "m", 1, 1),
            event("2026-07-17T16:00:00.000Z", "m", 10, 10),
        ];
        let agg = aggregate(&events, GroupBy::Day, &tz(), &Pricing::default()).unwrap();
        // 末行为合计
        assert_eq!(agg.groups.len(), 3);
        assert_eq!(agg.groups[0].key, "2026-07-17");
        assert_eq!(agg.groups[0].tokens.input, 1);
        assert_eq!(agg.groups[1].key, "2026-07-18");
        assert_eq!(agg.groups[1].tokens.input, 10);
        assert_eq!(agg.totals.requests, 2);
    }

    #[test]
    fn test_aggregate_by_model_and_project() {
        let events = [
            event("2026-07-17T08:00:00.000Z", "tencent/hy3:free", 1, 1),
            event("2026-07-17T08:01:00.000Z", "claude-sonnet-4-5", 2, 2),
            {
                let mut e = event("2026-07-17T08:02:00.000Z", "claude-sonnet-4-5", 3, 3);
                e.project = "proj-b".into();
                e
            },
        ];
        let agg = aggregate(&events, GroupBy::Model, &tz(), &Pricing::default()).unwrap();
        assert_eq!(agg.groups.len(), 3); // Hy3、Claude、合计
        // Model 维度的 key 是等价身份键；label 取公开规范目录中的发布方名称。
        assert_eq!(agg.groups[0].key, "claudesonnet45");
        assert_eq!(
            agg.groups[0].label.as_deref(),
            Some("Claude Sonnet 4.5 (latest)")
        );
        assert_eq!(agg.groups[0].tokens.input, 5);
        // Task 1：默认空价格表 → 所有模型 unknown（无编译期兜底）。
        assert!(agg.groups[0].unknown_pricing);
        assert_eq!(agg.groups[0].unknown_tokens.input, 5);
        assert_eq!(agg.groups[1].key, "tencent/hy3");
        assert_eq!(agg.groups[1].label.as_deref(), Some("Hy3"));
        assert!(agg.groups[1].unknown_pricing);
        assert_eq!(agg.groups[1].unknown_tokens.input, 1);
        assert_eq!(agg.totals.unknown_tokens.input, 6);

        let agg = aggregate(&events, GroupBy::Project, &tz(), &Pricing::default()).unwrap();
        assert_eq!(agg.groups.len(), 3);
        assert_eq!(agg.groups[0].key, "proj-a");
        assert_eq!(agg.groups[0].tokens.input, 3);
        assert_eq!(agg.groups[1].key, "proj-b");
        assert_eq!(agg.groups[1].tokens.input, 3);
    }

    #[test]
    fn mixed_source_unknown_group_keeps_label_but_prices_each_request() {
        let path = std::env::temp_dir().join(format!(
            "tokenscope-aggregate-mixed-unknown-{}.toml",
            std::process::id()
        ));
        std::fs::write(
            &path,
            "[[model]]\nprefix = \"unknown\"\ninput = 1.0\noutput = 2.0\ncache_write = 3.0\ncache_read = 4.0\n",
        )
        .unwrap();
        let (pricing, warnings) = Pricing::load(Some(&path), None, None);
        assert!(warnings.is_empty(), "{warnings:?}");

        let mut codex = event("2026-07-17T08:00:00Z", "UNKNOWN", 100, 20);
        codex.agent = AgentKind::Codex;
        codex.cache_write_tokens = 6;
        codex.cache_read_tokens = 3;
        let mut ag = event("2026-07-17T08:01:00Z", UNKNOWN_MODEL, 7, 11);
        ag.agent = AgentKind::AntigravityCli;
        ag.cache_write_tokens = 13;
        ag.cache_read_tokens = 17;
        let ag_tokens = TokenCounts::from_event(&ag);
        let estimate = pricing
            .estimate_for_agent(
                codex.agent,
                &codex.model,
                &TokenCounts::from_event(&codex),
                codex.ts,
            )
            .expect("Codex 中同身份的原始模型仍可按正常费率计价");
        assert!(estimate.cost > 0.0 && estimate.unknown.is_zero());

        let ordinary = aggregate(
            std::slice::from_ref(&codex),
            GroupBy::Model,
            &tz(),
            &pricing,
        )
        .unwrap();
        assert_eq!(ordinary.groups[0].key, "unknown");
        assert_eq!(ordinary.groups[0].label.as_deref(), Some("UNKNOWN"));

        let mut events = [codex, ag];
        for _ in 0..2 {
            let mixed = aggregate(&events, GroupBy::Model, &tz(), &pricing).unwrap();
            assert_eq!(mixed.groups.len(), 2, "同身份模型组与合计行");
            let group = &mixed.groups[0];
            assert_eq!(group.key, "unknown");
            assert_eq!(group.label.as_deref(), Some(UNKNOWN_MODEL));
            for row in [group, &mixed.totals] {
                assert_eq!(row.requests, 2);
                assert_eq!(row.tokens.input, 107);
                assert_eq!(row.tokens.output, 31);
                assert_eq!(row.tokens.cache_write, 19);
                assert_eq!(row.tokens.cache_read, 20);
                assert_eq!(row.total_cost_usd, Some(estimate.cost));
                assert!(row.cost_partially_unknown);
                assert_eq!(row.unknown_tokens, ag_tokens);
            }
            events.reverse();
        }
    }

    #[test]
    fn test_aggregate_by_agent() {
        let mut e2 = event("2026-07-17T08:01:00.000Z", "m", 2, 2);
        e2.agent = AgentKind::Codex;
        let events = [event("2026-07-17T08:00:00.000Z", "m", 1, 1), e2];
        let agg = aggregate(&events, GroupBy::Agent, &tz(), &Pricing::default()).unwrap();
        assert_eq!(agg.groups.len(), 3); // claude-code、codex、合计
        assert_eq!(agg.groups[0].key, "claude-code");
        assert_eq!(agg.groups[0].requests, 1);
        assert_eq!(agg.groups[1].key, "codex");
        assert_eq!(agg.groups[1].requests, 1);
        assert_eq!(agg.groups[0].agents, ["claude-code"]);
        assert_eq!(agg.totals.requests, 2);
        assert_eq!(agg.totals.agents, ["claude-code", "codex"]);
    }

    /// SF05：预设近 N 天 = `[起始自然日, 今天]` 闭区间，不含未来日期。
    /// 固定上海"今天"（注入 as_of，不读系统时钟），覆盖：前一日、起点、
    /// 今天 23:59:59.999999、未来一天，以及 UTC 与统计时区跨日。
    #[test]
    fn preset_days_excludes_future_dates() {
        let tz = tz();
        // 上海今天 = 2026-08-10（UTC 当日 16:00 起才算上海 08-11）。
        let as_of = "2026-08-10T12:00:00+08:00[Asia/Shanghai]".parse().unwrap();
        // 近 2 天 → [08-09, 08-10] 闭区间。
        let r = preset_days_range(&as_of, 2).unwrap();
        assert_eq!(r.from.to_string(), "2026-08-09");
        assert_eq!(r.to.to_string(), "2026-08-10");

        let mk = |ts: &str| event(ts, "m", 1, 1);
        let events = vec![
            // 前一日（上海 08-09 10:00 = UTC 02:00）→ 含。
            mk("2026-08-09T02:00:00Z"),
            // 起点当刻（上海 08-09 00:00:00 = UTC 08-08T16:00:00Z）→ 含。
            mk("2026-08-08T16:00:00Z"),
            // 今天 23:59:59.999999（UTC 15:59:59.999999）→ 含。
            mk("2026-08-10T15:59:59.999999999Z"),
            // 未来一天（上海 08-11 00:00:01）→ 排除（旧实现含未来）。
            mk("2026-08-10T16:00:01Z"),
            // 前天（上海 08-08）→ 区间外排除。
            mk("2026-08-08T15:59:59Z"),
        ];
        let kept = filter_preset_days(events, &tz, r);
        assert_eq!(kept.len(), 3, "起点/前日/今天23:59:59 含，未来与区间外排除");

        // days=0 按既有约定归一为 1；days=1 → [今天, 今天]。
        let r1 = preset_days_range(&as_of, 0).unwrap();
        assert_eq!(r1.from, r1.to);
        assert_eq!(r1.to.to_string(), "2026-08-10");

        // 超大 days：日期减法超界返回可读错误，不 panic（旧实现 expect）。
        let err = preset_days_range(&as_of, u32::MAX).unwrap_err();
        let msg = format!("{err:#}");
        assert!(msg.contains("超出可表示范围"), "可读错误: {msg}");
    }

    /// SF05：一次查询冻结一个 today——as_of 由入口解析一次后贯穿整个
    /// 过滤；跨午夜（as_of 变为 00:00:01）属于下一次查询，不会在同一
    /// 次过滤中出现第二个"今天"。
    #[test]
    fn one_query_uses_one_today_across_midnight() {
        let tz = tz();
        // 查询冻结在 上海今天 23:59:59.999999（午夜前一瞬）。
        let as_of: jiff::Zoned = "2026-08-10T23:59:59.999999999+08:00[Asia/Shanghai]"
            .parse()
            .unwrap();
        let range = preset_days_range(&as_of, 1).unwrap();
        assert_eq!(range.to.to_string(), "2026-08-10", "冻结 as_of 的今天");

        let boundary = vec![
            // 上海 08-10 23:59:59 → 今天内，含。
            event("2026-08-10T15:59:59Z", "m", 1, 1),
            // 上海 08-11 00:00:01 → 冻结查询中的"未来"，排除。
            event("2026-08-10T16:00:01Z", "m", 1, 1),
        ];
        let kept = filter_preset_days(boundary, &tz, range);
        assert_eq!(kept.len(), 1, "同一查询内不允许第二个 today");
        assert_eq!(
            kept[0].ts.to_zoned(tz.clone()).date().to_string(),
            "2026-08-10"
        );

        // 跨日之后的新查询：as_of 解析为 08-11，近 2 天 = [08-10, 08-11]，
        // 原边界事件（08-10 23:59:59 / 08-11 00:00:01）都落在区间内。
        let as_of_next: jiff::Zoned = "2026-08-11T00:00:01+08:00[Asia/Shanghai]".parse().unwrap();
        let range_next = preset_days_range(&as_of_next, 2).unwrap();
        assert_eq!(range_next.from.to_string(), "2026-08-10");
        let events_next = vec![
            event("2026-08-10T15:59:59Z", "m", 1, 1),
            event("2026-08-10T16:00:01Z", "m", 1, 1),
        ];
        assert_eq!(filter_preset_days(events_next, &tz, range_next).len(), 2);
    }
}
