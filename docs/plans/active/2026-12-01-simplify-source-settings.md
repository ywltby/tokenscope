# 设置页「数据源」精简与全链路十进制精确计费实施计划

**状态**　已在 `feat/simplify-source-settings` 实施，基于 `v0.10.2` 的 `origin/main`（`de5a041`）。独立的 `fix/test-temp-cleanup` 分支不包含在本次交付中。

**目标**　包含两项改动：
1. **设置页「数据源」彻底做减法与合规同步**：将「自动读取间隔」上移至卡片顶部，其下 5 个应用仅显示「应用名 + 单一总开关」，移除自动发现开关、默认目录行卡片与子开关、应用说明文案、追加目录输入框与底部大段说明；后端 `settings.toml` 结构、升级迁移、默认目录及环境变量自动发现保持 100% 向后兼容；仅当检测到老用户配置文件中存在旧版自定义来源配置时，按需在对应应用下方露出一行「重置为默认」（二次确认弹窗），普通用户完全不可见；同步修订随包隐私政策（共同同意修订号 `5 → 6`）及相关文档，使界面与政策承诺完全一致。
2. **全链路升级为十进制精确计费（方案 2）**：将后端 JSON/TOML 原始数字文本解析、OpenRouter 单位换算、CCS 来源费用读取、请求计价、日汇总可证明费率裁决、分组与总计累加全部迁至零依赖任意精度十进制 `Decimal`（经 IPC 传输规范十进制字符串），根除 `f64` 精度截断（包括 >15 位长小数、OpenRouter `× 10^6` 漂移、累加顺序漂移与 JS `(1.005).toFixed(2) = "1.00"` 误差）；严格维护查询 256 MiB 保留内存预算与旧版 CCS 日汇总重导边界不变量；主界面按纯十进制字符串标准四舍五入展示两位小数，悬浮详情原样去尾零展示精确十进制（总览卡首行标签改为「当前范围费用」）。

## 1. 背景与设计依据

### 1.1 设置页「数据源」精简与隐私政策同步

- 绝大多数桌面用户的 AI 编程工具日志均位于默认目录（`~/.claude/projects`、`~/.codex/sessions`、`~/.workbuddy/projects`、`~/.workbuddy-ai/projects`、`~/.gemini/antigravity-cli`），在「数据源」分区实际只需要决定是否采集该应用。
- 现有界面在五个应用下分别平铺「自动发现」开关、默认目录行卡片与子开关、应用说明文字、「追加日志目录」输入框与「添加」按钮，信息密度过重且违背 `DESIGN.md` 第 1 节「少即是多」的原则。
- **合规一致性约束**：随包隐私政策 `docs/privacy.md` 第 43 行与第 120 行明确承诺用户可在设置中自由添加、启停或移除手动追加的工作目录；「重置为默认」只能一次清空该应用的自定义配置，不能替代逐目录管理。同时 `scripts/bump_version.py:277` 强制要求修改 `docs/privacy.md` 时必须递增共同同意修订号。因此本计划同步修订 `docs/privacy.md`、将 `PRIVACY_POLICY_REVISION` 从 `5` 递增至 `6`、同步更新 `README.md` / `DESIGN.md` / `docs/stats-semantics.md` / `CLAUDE.md`，并补齐修订 5 旧同意失效后的门禁验收。
- 仓库既有的 `v0.10.2` 及之前 7 起点升级基线矩阵与 `SETTINGS_FORMAT_REVISION = 4` 契约保持不变；后端 `settings.toml` 历史字段与 `CLAUDE_CONFIG_DIR` / `CODEX_HOME` 环境变量发现继续兼容。

### 1.2 全链路十进制精确计费（方案 2）

- 现状全链路存在多处 `f64` 精度损失点，仅靠前端改展示格式无法消除：
  1. **原始文本入库前即丢位**：OpenRouter 裸 JSON 数字（`openrouter.rs:43` 的 `PriceInput::Number(f64)` 及 `ApiEntry` 先反序列化为 `serde_json::Value`）、`models.dev` JSON 数字以及外置 `pricing.toml`（`toml::from_str` 经 `visit_f64`）在进入业务层前就已被截断为 `f64`，导致相邻 19 位长小数（如 `0.1234567890123456789` 与 `0.1234567890123456790`）坍缩为同一值；OpenRouter 后续 `v * 1_000_000.0` 更会直接引入 `0.00000014 * 1e6 = 0.14000000000000001` 噪声。
  2. **计价、日汇总裁决与累计**：单行公式 `tokens as f64 / 1_000_000.0 * p`（`pricing.rs`）与大量请求的 `+=` 累计（`aggregate.rs`）均在 `f64` 中完成，既产生尾数噪声又破坏加法结合律；日汇总 `rollup.rs` 依赖 `1e-12` / `1e-15` / `1e-9` 浮点容差做费率相等与线性可行性判断。
  3. **CCS 导入与前端舍入**：`history.db` 的 `ccs_daily_usage.source_cost_usd` 与 `event_origins.source_cost_usd` 本身已是 `TEXT` 列，但导入与读取时都绕道 `f64`；前端 `formatMoney` 基于 JS `number` 的 `toFixed(2)` 存在二进制舍入偏差（如 `(1.005).toFixed(2) === "1.00"`），且悬浮详情此前复用了两位舍入口径，导致 `$33088.99 + $12144.00` 显示合计 `$45233.00` 的表观偏差。
- **技术选型（零新增外部 crate 的 `Decimal` + `BigRat` + 原始文本直解析）**：
  - 复用 `crates/tokenscope-core/src/bigint.rs` 既有的 $10^{18}$ 进制零依赖 `BigUint`（`Small(u64)` 零堆分配快路径 + `Big(Vec<u64>)` 任意精度升级）构建 `Decimal` 与内部有理数 `BigRat`，不引入 `rust_decimal`（无外部 crate、无 96 位/`scale ≤ 28` 截断上限）。
  - JSON 入口启用已锁定 `serde_json` 的内置 `features = ["raw_value"]`（零新依赖，且不改变全局 `serde_json::Number`），以 `Box<serde_json::value::RawValue>` 直取原始数字/字符串文本构造 `Decimal`；TOML 入口复用已锁定 `toml = "1.1.6"` 自带的 `toml::Spanned`，直接按 span 切片原文件字节构造 `Decimal`，全程不经过 `f64`。
  - 数值上限按**数学数量级 `msb_exp10 = exp10 + decimal_digits(coeff) - 1`**（单调不随尾零剥离跳变）区分**输入上限 / 累计中间护栏 / 最终输出上限**，杜绝因排列顺序或分组拆分不同导致一边成功、一边报错。
  - 全部持久化 `Decimal` 字段（价格表、日汇总选择集、下钻行来源费用、首次翻页按需生成的下钻行费用）统一纳入查询子系统 256 MiB 保留字节预算记账，不留未记账堆增长。

## 2. 必须保持的不变量

1. **普通用户「数据源」界面极简**
   - 「数据源」卡片顶部先放置「自动读取间隔」设置行（原位于卡片底部，本次上移至卡片顶部），其下以发丝线分隔 5 个应用（Claude Code、Codex、WorkBuddy、WorkBuddy AI、Antigravity CLI）的紧凑设置行（与「通用」区同风格）：**左侧仅应用名，右侧仅一个总开关**。
   - 不显示「自动发现」开关、不显示默认目录卡片与子开关、不显示「默认自动 / 可读取」标签、不显示只读路径行、不显示应用简短说明（原 `AGENT_NOTES`）、不显示「追加日志目录」输入框与「添加」按钮、不显示底部 `sourcesHelp` 长说明。
   - 完整生效目录路径继续保留在「用量数据 → 技术详情」中可查。
2. **隐私合规与同意门禁一致**
   - 同步修订 `docs/privacy.md` 移除对设置页逐目录增删/启停的承诺，如实描述应用总开关与历史自定义配置一键重置；将 `PRIVACY_POLICY_REVISION` 由 `5` 递增至 `6`（满足 `scripts/bump_version.py:277` 发布门禁）。
   - 修订 1–5 的旧同意在升级后自动失效，未重新点击「同意并继续」形成修订 6 有效同意前，全部业务读取与受保护业务命令（含新增的 `source_paths_reset_default`）一律由 `privacy::require_ready` 拒绝，拒绝退出不触碰任何业务文件。
   - 全部新增/调整样式仅使用 `frontend/src/styles/tokens.css` 语义 token，明暗双主题与 WCAG 对比度符合 `DESIGN.md` 要求，不散落硬编码十六进制色值。
3. **后端配置、历史库与升级矩阵零破坏**
   - `SETTINGS_FORMAT_REVISION` 保持 `4`、`HISTORY_SCHEMA_VERSION` 保持 `6`、`cache.rs::SCHEMA_VERSION` 保持不变。
   - `scripts/fixtures/settings_migrations.json` 与 `scripts/upgrade_fixture.py` 零改动；`pricing_index` 在 `scripts/upgrade_baselines.py` 中不参与起点分组键（`ORIGIN_GROUP_KEYS`），递增 `INDEX_VERSION` 不会扩张 7 起点升级矩阵。
   - 既有落盘文件零破坏离线读取：旧版 `pricing.toml`、旧版 `pricing-modelsdev.json` / `pricing-openrouter.json` 与旧版 `history.db` 均无需迁移直接加载（旧文件历史上已截断的位数按现存文本原样保留，不编造已丢失数字）。
   - **升级后重导同一份 CCS 日汇总绝不改变请求数与覆盖边界**：对请求数与四桶用量完全一致、仅因旧版 `f64` 截断导致金额文本不同的存量日汇总（如旧库 `"12144.004567890124"` 对应新解析精确值 `"12144.004567890123456789"`），预览按「未变化（`Unchanged`）」处理（不判冲突），提交时只原位补齐 `source_cost_usd`（及变化的 `source_tz`），**严禁改写 `import_run_id` 或 `revision`**，保证旧快照覆盖边界不动、两次导入之间新增的原生请求永不被吞。
4. **旧自定义配置按需「重置为默认」（普通用户完全不可见）**
   - 仅当某应用在 `settings_get` 返回的配置中满足以下任一条件时，才认定存在旧版自定义来源配置，并**仅在该应用下方**渲染一行轻量提示与「重置为默认」按钮：
     - `auto_discover === false`
     - `excluded_auto_paths.length > 0`
     - `additional_paths.length > 0`（含启用或已停用条目）
     - `dir` 为非空字符串（旧版 v1 尚未迁移时的兜底）
   - 仅使用默认目录或环境变量（`CLAUDE_CONFIG_DIR`、`CODEX_HOME`）不触发该提示。
   - 点击「重置为默认」先弹出 `<NModal>` 二次确认弹窗（明确说明仅恢复该应用默认自动发现与目录配置、保留当前总开关与全部历史用量、不影响其他应用；支持取消、遮罩与 `Escape` 关闭）。确认后才调用后端命令，在事务锁内只修改目标应用槽位：**保留目标应用当前 `enabled` 总开关值**，将 `auto_discover` 设为 `true`、清空 `excluded_auto_paths` 与 `additional_paths`、清除旧 `dir` 与 `legacy_format = false`；**不改动其余 4 个应用配置，绝不删除已保存的历史用量**。
5. **汇总页与设置页复用同一后端故障判定**
   - 设置页「数据源」区的异常提示**不**自行从 `source_paths_list` 拼凑规则，而是直接消费后端 `source_status_with`（`report.rs:4468-4559`）产出的同一套权威故障状态与诊断明细。
   - 正常可读、空目录与未安装目录不在「数据源」区显示任何路径或状态文本；凡汇总页横幅报告异常并引导「去设置 ›」的故障——包括**文件级目录联接/符号链接冲突**（`discover_round` 的 `file_conflict_sources`）、跨应用根级冲突、无权限/非目录、以及旧版显式 `dir` 或自定义目录缺失——在设置页对应应用下方均有明确诊断；同时严格沿用 `CODEX_HOME` 成对规则（`sessions` 可读且仅缺 `archived_sessions` 时两端均不误报）。
6. **全链路十进制精确、顺序无关上限、内存预算受控与主副展示分层**
   - **原始文本直入 `Decimal`**：JSON 与 TOML 价格数字均从原始文本直接构造 `Decimal`，同值数字与字符串完全等价，相邻 >15 位长小数精确可区分。
   - **顺序无关的数值上限**：以单调数量级 `msb_exp10` 与最低位 `lsb_exp10` 区分输入上限、累加中间护栏与最终输出上限；同一批非负费用无论如何排列或按何维度分组，要么全部成功且逐位一致，要么全部越界报错。
   - **256 MiB 保留预算全覆盖**：价格表 `Decimal` 系数、日汇总选择集与下钻行来源费用、以及首次翻页按需生成的下钻行费用全部计入 `MAX_RETAINED_QUERY_BYTES` 预算，超限时显式拒绝而不缓存未记账内存。
   - **主副展示分层**：主界面（总览英雄卡、聚合表费用列、请求明细表费用列）采用纯十进制字符串 **half-up 标准四舍五入**保留既有两位/四位/六位展示策略；悬浮详情使用 `"exact"` 原样去尾零展示精确十进制（`$12144` / `$12144.5` / `$45232.998`，`0` 保持 `"$0.00"`，`null`/非法保持「未知」，极小非零清晰科学记数法）；总览大卡片悬浮浮层首行标签改为「当前范围费用」，表格行与 CCS 日汇总下钻行保持「本行费用」。

## 3. 分层实施任务

### 3.1 后端：零依赖 `Decimal`、内部 `BigRat` 与原始数字文本解析

| 文件 | 改动要点 |
| --- | --- |
| `crates/tokenscope-core/Cargo.toml` | 为已锁定的 `serde_json` 启用内置 `features = ["raw_value"]`（零新增外部 crate、不改变 `serde_json::Number` 全局行为）。 |
| `crates/tokenscope-core/src/bigint.rs` | 为 `BigUint` 补充 `pub(crate)` 底层算术原语（继续保持零外部依赖与 `Small(u64)` 零堆分配快路径）：受检减法 `checked_sub`、乘法 `mul_u64` / `mul_big`、十进制移位 `mul_pow10`、带余除法 `div_rem_u64` / `div_rem_big`、最大公约数 `gcd`、十进制位长 `decimal_digits` 与去尾零 `strip_trailing_decimal_zeros`（利用现有 $10^{18}$ 分片直接整块处理）。 |
| `crates/tokenscope-core/src/decimal.rs`（新增） | 实现规范化任意精度有符号十进制类型 `Decimal { neg: bool, coeff: BigUint, exp10: i32 }`（0 唯一表示为 `neg=false, coeff=0, exp10=0`；非零 `coeff` 不含尾随十进制 0）：<br>1. **单调数量级与三层数值上限**：定义数学数量级 `msb_exp10() = exp10 + decimal_digits(coeff) - 1`（`floor(log10(|x|))`，对非负加法严格单调，不随尾零剥离跳变）与最低小数位 `lsb_exp10() = exp10`：<br>　- **输入解析上限**（`parse_input` / `from_raw_json` / `from_raw_toml`）：`msb_exp10 ≤ 308`、`lsb_exp10 ≥ -308`、有效数字位宽 `≤ 128`（覆盖 `1e308` 单价测试，阻断恶意超长串/大指数 DoS）；<br>　- **累计中间护栏**（`checked_add` / `checked_sub` / `checked_mul` / `checked_mul_pow10`）：采用宽于输出的中间护栏（如 `msb_exp10 ≤ 1024`、`lsb_exp10 ≥ -1024`、系数位宽 `≤ 2048`），使非负累加中所有中间和永不早于最终和触发误报，亦允许正负抵消；<br>　- **最终输出上限**（`validate_output_bounds`，在单行计价落定与分组/总计输出前统一执行）：`msb_exp10 ≤ 1000`、`lsb_exp10 ≥ -1000`。由此对任意非负费用集合（含 `5e1000`、`5e1000`、`1e1000` 及边界内 `5e999`、`5e999`、`1e999`），任何排列顺序与分组拆分的成败及结果 100% 一致。<br>2. **无损原始文本解析**：`FromStr` 严格解析普通十进制与科学记数法字符串（支持前导 `+`/`-`，拒绝空串/`NaN`/`Inf`/非法字符）；提供 `parse_raw_json_number(&str)` 与 `parse_raw_toml_number(&str)`（剔除已验证 TOML 数字中的下划线 `_`）直接构造 `Decimal`，**完全不经 `f64`**；提供 `to_legacy_f64_string(&self) -> Option<String>` 仅用于识别旧版 v0.10.2 落库的 CCS `f64` 截断金额。<br>3. **堆内存记账与序列化**：提供 `heap_bytes(&self) -> usize`（委托 `self.coeff.heap_bytes()`，`Small(u64)` 为 0、`Big` 返回真实容量字节数）；实现精确 `Eq`/`Ord`/`Hash`；`Display` / `to_canonical_string()` 输出规范去尾零十进制串（`0` → `"0"`，常规范围无尾随零普通小数，极端指数规范科学记数法）；`Serialize` 一律输出 JSON 字符串；`Deserialize` 优先经原始 JSON 字符串/数字文本反序列化，确保无损往返。<br>4. **内部有理数 `BigRat`**：基于有符号 `BigInt`（`neg + BigUint`）实现 `pub(crate)` 精确有理数加减乘除与比较，供 `pricing/rollup.rs` 的线性可行性求解器使用。 |
| `crates/tokenscope-core/src/lib.rs` | 导出 `pub mod decimal;`。 |

### 3.2 后端：价格源原始文本直解析、计价引擎、日汇总裁决与价格表内存记账

| 文件 | 改动要点 |
| --- | --- |
| `crates/tokenscope-core/src/openrouter.rs` | 1. 改写 `ApiEntry` 反序列化（`openrouter.rs:522`）：不再先转 `serde_json::Value`（那会把全部 JSON 数字截断为 `f64`），改为先反序列化为 **`Box<serde_json::value::RawValue>`**，再用 `serde_json::from_str::<ApiModel>(raw.get())` 解析；失败时仅从该 raw 文本按轻量元数据提取 `id`/`name`。<br>2. `PriceInput` 改用 `Box<serde_json::value::RawValue>`：裸 JSON 数字直接对 `raw.get()` 调用 `Decimal::parse_raw_json_number`，JSON 字符串解码后直接 `Decimal::parse_input`（两者完全走同一条无损路径，绝不经 `f64`）；`null`/空串 = `None`；布尔/数组/对象/非法数字串保留原始形态报原诊断并整条拒绝。<br>3. `fetch_openrouter` 直接读响应体文本/字节流走 `serde_json::from_str::<ApiResponse>`（避免中间 `Value` 转换）。<br>4. `SnapshotEntry` 与 `SnapshotOverride` 的价格字段改为 `Option<Decimal>`（新快照写出规范字符串；读旧 v1/v2 快照里的裸 JSON 数字经 `RawValue` 原文保真读取）。 |
| `crates/tokenscope-core/src/modelsdev.rs` | `ApiCost` / `ApiTierRates` / `ApiTier` 的价格字段改用 `Box<serde_json::value::RawValue>` 原始价格输入类型（裸 JSON 数字与 JSON 字符串同等直入 `Decimal`，保留非法形态供校验拒绝，完全不经 `f64`）；`SnapshotEntry` 与 `SnapshotSegment` 价格字段改为 `Option<Decimal>`（读旧 v1–v4 快照的裸 JSON 数字经 `RawValue` 原文保真读取；v1 缓存 `0` 降级未知判断改用 `v.is_zero()`）；`given_rates_match` 使用 `Decimal` 精确相等。 |
| `crates/tokenscope-core/src/pricing.rs` | 1. `RateSpec::Fixed(Decimal)`：`Serialize` 输出规范字符串 / `"same_as_input"` / `null`；`Deserialize` 经 `RawValue` 同时无损接受裸 JSON 数字、十进制字符串、`"same_as_input"` 与 `null`。<br>2. **外置 `pricing.toml` 原始文本直解析（`pricing.rs:2731`）**：`ExternalModel` / `ExternalSegment` / `ExternalSchedule` / `ExternalPeriod` 的单价字段改用 `Option<toml::Spanned<RawTomlRate>>`（复用 `toml = "1.1.6"` 内置 `Spanned`，零新依赖）。反序列化后按 `spanned.span()` 直接切片 `pricing.toml` 原文 `&text[span]`：裸 TOML 数字（含下划线 `1_000.5` 与科学记数法）直入 `Decimal::parse_raw_toml_number`（**绝不经 `f64`**）；字符串解引号后识别 `"same_as_input"` 或直入 `Decimal::parse_input`；`nan`/`inf`/负值/非法串保留为 `Invalid(raw)`，单条非法 `[[model]]` 仍**逐条拒绝并出诊断**而不拖垮整份 `pricing.toml`。<br>3. OpenRouter 换算（基础价、overrides、分档派生）改用精确移位 `v.checked_mul_pow10(6)`，彻底消除 `0.00000014 * 1e6` 漂移。<br>4. `anthropic_derived_tiers` 改用精确 `Decimal` 算术：`write == input * Decimal("1.25")` 且 `one_hour = input * 2`（移除 `1e-9` 容差）。<br>5. `CostLine.unit_price: Option<Decimal>`、`CostLine.subtotal: Decimal`、`CostEstimate.cost: Decimal`；`push_cost_line` 精确计算 `tokens × unit_price × 10^-6`（合并指数后再检输出上限，确保 `1M × 1e308 / 1M` 无中间溢出），超输出上限或中间护栏时沿用 `F04` 语义置 `overflow = true` 并将 token 记入 `unknown`。<br>6. 候选择优比较（`estimate`）使用 `Decimal` 精确 `Ord`（相邻 19 位长小数可精确分出高下）。<br>7. **价格表保留字节记账（`pricing.rs:2358`）**：更新 `Pricing::retained_bytes()` → `plan_bytes()`，新增 `rates_bytes(&PriceRates)` 把 `base`、每个 `segment.prices`、每个 `schedule.prices`、`period.prices`、`schedule.segments` 及 `cache_write_tiers` 中全部 `RateSpec::Fixed(d)` 的 `d.heap_bytes()` 计入预算。<br>8. **`INDEX_VERSION` 由 `11` 递增至 `12`**：使旧 `v11` `pricing-index.json`（可能含 `f64` 漂移单价）升级后自动离线重建；`persistent_format.rs` 自动同步，`upgrade_baselines.py` 不受影响。 |
| `crates/tokenscope-core/src/pricing/rollup.rs` | 1. `UnitProbe.prices`、`Ledger.possible`、`Ledger.proved()`、`base` 候选匹配、`force_unpriced` 全部迁至 `Decimal`；费率一致判定改用精确 `==`（移除 `(f - v).abs() < 1e-12`）。<br>2. `could_win` 与 `lp_max` 迁至 `BigRat` 精确高斯消元（先按共同最小 `exp10` 归一化为整数矩阵再求解），彻底消除 `1e-12` 主元阈值、`1e-15` 消元阈值与 `1e-9` 可行性容差；若对手数超过 `MAX_LP_RIVALS` 或极端指数跨度超过安全阈值，维持既有保守兜底返回 `true`。 |

### 3.3 后端：CCS 旧精度静默补齐、历史库、聚合、查询预算、统一故障诊断与隐私修订 6

| 文件 | 改动要点 |
| --- | --- |
| `crates/tokenscope-core/src/import/ccs.rs` | `request_write` 与 `rollup_write` 将 `raw.total_cost_usd` 直接 `Decimal::parse_input(s.trim())`（移除 `.parse::<f64>()`）；非法串保持 `None`，有效十进制原样保真。 |
| `crates/tokenscope-core/src/history.rs` | 1. `EventOrigin.source_cost_usd`、`DailyRollupWrite.source_cost_usd`、`StoredRollup.source_cost_usd` 均改为 `Option<Decimal>`；继续读写既有 `TEXT` 列（**`HISTORY_SCHEMA_VERSION` 保持 `6` 不变**，旧库零迁移）。<br>2. **旧 `f64` 精度金额补齐规则（解决升级重导误冲突与边界推进风险）**：新增辅助判定，在 `request_count` 与四桶 token 完全一致时分三种情形：<br>　- `existing_dec == incoming_dec`（语义相等，如 `"1.50"` 与 `"1.5"`）：`RollupClass::Unchanged`，不更新金额与 `import_run_id`；<br>　- `existing_dec != incoming_dec` 且 `incoming_dec.to_legacy_f64_string() == existing_raw_cost`（证明旧库仅因 v0.10.2 `f64` 截断丢失尾数，如 `"12144.004567890124"` 对应 `"12144.004567890123456789"`）：`classify_rollup` 返回 **`RollupClass::Unchanged`**（不报冲突）；`upsert_daily_rollup` 仅原位更新 `source_cost_usd` 为精确规范串（及变化的 `source_tz`），**严禁修改 `import_run_id` 与 `revision`**（保留原快照边界、不吞两批间新增明细），计 `summary.unchanged += 1`、`changed = true`，后续再导完全幂等；<br>　- 其他金额差异：仍判 `RollupClass::Conflicting`，保持既有冲突语义。 |
| `crates/tokenscope-core/src/aggregate.rs` | `Group.{cost_usd, source_cost_usd, total_cost_usd}`、`RollupContribution.source_cost_usd`、`RollupCostParts.cost_usd` 全部迁至 `Decimal`；累加中间过程使用宽中间护栏 `checked_add`，并在每个分组与最终 `totals` 落定前统一执行 `validate_output_bounds()`，确保非负费用在不同排列顺序与不同分组维度下的成败和最终值逐位一致。 |
| `crates/tokenscope-core/src/report.rs`、`crates/tokenscope-core/src/query.rs` | 1. **DTO 迁移**：`EventCostBreakdown.cost_usd`、`EventRow.cost_usd`、`RollupRowMeta.{cost_usd, total_cost_usd, source_cost_usd}`、`DrillRollupRow.source_cost_usd`、`DrillRollupCost.cost_usd` 全部迁至 `Decimal`。<br>2. **256 MiB 保留预算全覆盖（`report.rs:3919`、`query.rs:491`）**：<br>　- `RollupSelection` 新增 `retained_bytes()`（计入 `contributions` 缓冲、字符串及每条 `source_cost_usd` 的 `Decimal::heap_bytes()`）并纳入 `query::snapshot_retained_bytes()`；<br>　- `RollupDrillIndex::retained_bytes()` 补计每行 `source_cost_usd` 的 `Decimal::heap_bytes()`；<br>　- `DrillRollupRow.cost` 由无预算检查的 `OnceLock` 改为预算受控缓存单元（`Mutex<Option<Result<DrillRollupCost, String>>>`）：首次翻页算出 `DrillRollupCost` 后，先计算新增堆字节 `delta = cost_usd.heap_bytes() + unknown_tokens.heap_bytes()`（错误分支含错误串容量），若 `delta > 0` 则经 `QuerySnapshot::try_charge_retained_bytes(delta)` 向该会话的 `QuotaReservation` 原子追记额度（不足时尝试回收可回收空闲会话，仍不足则**明确报错且不缓存该次结果**；`QuerySnapshot` 释放时按最终累加后的总 `bytes` 完整归还额度）。<br>3. **统一来源故障诊断（`report.rs:4468-4559`）**：扩展 `SourceStatus` 增加后端产出的 `diagnostics: Vec<String>`（`#[serde(default, skip_serializing_if = "Vec::is_empty")]`），在 `source_status_with` 同一次 `resolve_sources + discover_round` 中统一汇总该应用全部真实故障说明——含**文件级联接/符号链接认领冲突**（`diagnostics.file_conflict_sources`）、跨应用根级冲突、无权限/非目录，以及遵循 `legacy_explicit` 与 `codex_env_ready` 规则的显式缺失根。汇总页与设置页共用这一份后端诊断结论。 |
| `crates/tokenscope-core/src/settings.rs`、`docs/privacy.md` | 1. 修订 `docs/privacy.md`（页眉共同同意修订号更新为 `6`、第 43 行与第 120 行改写为应用级启停与历史自定义配置一键重置说明、第 九.2 节新增「共同同意修订 6」记录）。<br>2. 将 `PRIVACY_POLICY_REVISION` 由 `5` 递增至 `6`；同步更新相关单测断言。 |
| `src-tauri/src/commands.rs`、`src-tauri/src/lib.rs`、`src-tauri/src/privacy.rs` | 1. `commands.rs` 新增 `source_paths_reset_default_impl(settings_path, agent)` 与 `#[tauri::command] pub async fn source_paths_reset_default(app, agent)`：经 `privacy::require_ready` 和 `parse_agent_str(agent)` 校验后，在 `tokenscope::settings::update` 事务锁内读取当前 `enabled = s.source_config(kind).enabled`，写入 `SourceConfig { enabled, ..SourceConfig::default() }`（仅经 `set_source_config(s, kind, next)?` 写回目标应用槽位），成功后调用 `crate::wake_collection_scheduler()`。保留既有来源命令维持兼容。<br>2. `lib.rs` 注册 `commands::source_paths_reset_default`。<br>3. `privacy.rs` 将 `"source_paths_reset_default"` 加入 `PROTECTED_COMMANDS`，确保同意修订 6 生效前与其他受保护命令同样被拒绝；同步更新修订号断言为 `PRIVACY_POLICY_REVISION`（6）。 |

### 3.4 前端：纯十进制金额格式化、悬浮详情精确展示与视图快照升级

| 文件 | 改动要点 |
| --- | --- |
| `frontend/src/types.ts` | 1. 新增 `export type MoneyValue = string | number;`（与 `TokenCountValue = number | string` 同构；Rust IPC 始终传规范十进制字符串），更新 `Group.{cost_usd, source_cost_usd, total_cost_usd}`、`RateSpecView`、`CostLine.{unit_price, subtotal}`、`EventCostBreakdown.cost_usd`、`EventRow.cost_usd`、`RollupRowMeta.{cost_usd, total_cost_usd, source_cost_usd}`；核查未使用的 `fmtCost` 并同步签名或清理。<br>2. `SourceStatus` 补充可选 `diagnostics?: string[]` 以承接后端统一故障明细。 |
| `frontend/src/lib/formatMoney.ts` | 1. `MoneyScenario` 扩展为 `"request" | "summary" | "unit" | "exact"`；入参类型改为 `MoneyValue | null | undefined`。<br>2. 实现**纯十进制字符串解析与舍入引擎**（不把字符串转成 JS `number` 或调用 `.toFixed()`）：解析普通小数与科学记数法，拒绝空串/非数字串/`NaN`/`±Infinity` → 返回「未知」；任何等价于 0 的值（`"0"`、`"0.00"`、`"-0"`、`"0e-5"`）一律返回 `"$0.00"`。<br>3. `scenario === "exact" | "unit"`：零舍入、默认去尾零精确输出——`1e-6 ≤ |v| < 1e21` 输出无尾随零普通小数（如 `$12144`、`$12144.5`、`$45232.998`、`$33088.994`、`$12144.004`、`$0.3`、`$3`、超 15 位长小数完整保留）；`< 1e-6` 或 `≥ 1e21` 输出无尾随零规范科学记数法（如 `$5e-7`、`$1e-8`）。<br>4. `scenario === "summary" | "request"`：纯十进制字符串**标准四舍五入（half-up）**（修正 `(1.005).toFixed(2) === "1.00"` 偏差）——`≥ 1` 两位、`< 1` 四位、`< 0.001` 六位（六位舍入后为 0 时输出 2 位尾数十进制科学记数法，如 `$1.00e-8`，绝不把极小非零显示为 `$0.00`）。 |
| `frontend/src/components/GroupCostBreakdownTooltip.vue`、`frontend/src/components/SummaryCards.vue` | 1. 触发器主文本（`.gcb-amount-main`）与 `aria-label` 继续使用 `props.displayText`（主界面两位小数）。浮层内部全部金额改用 `"exact"` 精确十进制（默认去尾零）：结果区主金额改为 `props.unknownOnly ? props.displayText : formatMoney(g.value.total_cost_usd, "exact")`；构成区 `estimateText` 改为 `formatMoney(g.value.cost_usd, "exact")`、`sourceText` 改为 `formatMoney(g.value.source_cost_usd ?? "0", "exact")`。一次覆盖总览卡（`SummaryCards.vue`）、聚合表费用列（`CostCell.vue`）及 CCS 日汇总下钻行（`EventTable.vue`）。<br>2. `GroupCostBreakdownTooltip.vue` 新增可选 prop `mainLabel?: string`（默认 `t("dashboard.groupCostMainLabel")` = 「本行费用」）；`SummaryCards.vue` 传入 `:main-label="t('dashboard.groupCostScopeLabel')"`（中文「当前范围费用」、英文 `"Current scope"`），聚合表行与 CCS 日汇总下钻行保持「本行费用」不变。 |
| `frontend/src/lib/costBreakdown.ts`、`frontend/src/components/CostBreakdownTooltip.vue` | `CostBreakdownTooltip.vue` 的 `cost` prop 改为 `MoneyValue`，表格单元格触发器 `displayCost` 保持 `"request"` 紧凑展示；`costBreakdown.ts` 浮层内部 `fmtMoney` 改调 `formatMoney(v, "exact")`，`fmtUnit` 接收 `MoneyValue` 调 `formatMoney(v, "unit")`，使请求级分项小计与估算合计在悬浮详情中展示精确十进制（去尾零）。 |
| `frontend/src/lib/viewSnapshot.ts` | 将 `SNAPSHOT_VERSION` 从 `26` 递增至 `27`，使旧版 `v26` 视图快照（内含 `f64` 精度金额）在升级后首次启动自动忽略并由精确十进制查询重建；筛选偏好、时区与历史数据不受影响。 |

### 3.5 前端：精简设置页「数据源」UI、统一故障展示与双语词条

| 文件 | 改动要点 |
| --- | --- |
| `frontend/src/views/Settings.vue` | 1. 扩展 `SettingsPayload` 的 `sources` 槽位字段类型（`enabled`、`auto_discover`、`excluded_auto_paths`、`additional_paths`、`dir`），新增纯函数 `hasLegacyCustomSourceConfig(config)` 计算各应用 `hasLegacyCustom[agent]`。<br>2. **「自动读取间隔」上移至「数据源」卡片顶部**（位于 5 个应用总开关行之前，与下方应用列表以发丝线分隔，去除原底部多余上边框样式）。<br>3. 「数据源」卡片内每应用一个 `.source-block`：主行左侧仅应用名（含保存中 / 保存失败状态），右侧仅一个 `<NSwitch>`（沿用 `aria-label="{agent} 启用"`）。<br>4. 移除 `AGENT_NOTES`、`agentAuto`、`setAgentAuto`、`addDrafts`、`addSource`、`setRowEnabled`、`removeRow`、`isRemovable`、`addSaving`、`sourceErrors`、`rowOpSaving`、`rowErrors`、`refreshAfterSaveError` 及对应模板（自动发现开关、目录卡片列表、追加输入框与添加按钮、底部 `sourcesHelp`）和无用 CSS。<br>5. 仅在 `hasLegacyCustom[agent]` 为真时按需渲染 `.source-legacy-row`（简短说明 +「重置为默认」`<NButton size="tiny">`）；点击打开 `<NModal>` 二次确认弹窗（沿用 `PrivacyExitDialog.vue` 玻璃浮层与 `tokens.css` 语义样式，`role="dialog" aria-modal="true"`，说明仅恢复该应用默认配置、保留当前总开关与全部历史用量、不影响其他应用，支持取消 / 遮罩 / `Escape` 关闭）。在弹窗内点击确认后防重入 loading 调用 `invoke("source_paths_reset_default", { agent })`，递增 `mutationEpoch`，成功后关闭弹窗、重读 `loadSettings()`、`loadSourceStatus()` 与 `loadSources()` 并 `emit("data-changed")`，提示行随之消失；失败时展示明确错误、保留可重试状态与提示行。<br>6. **应用级异常诊断复用后端 `source_status`**（已由 `settingsPreload.ts` 预载）：对各应用读取 `source_status`（按 `sourceIdOf(s.agent)` 归一），仅当存在总开关保存失败、重置失败或后端 `source_status` 报故障状态（`conflict` / `inaccessible` / `missing`）或携带非空 `diagnostics` 时，在对应应用下方按需展示故障诊断条；正常可读、空目录与未安装目录不渲染，并保证与汇总页「去设置 ›」的故障判定 100% 对齐。<br>7. 「用量数据 → 技术详情」继续经 `source_paths_list` 展示完整生效目录（`.tech-line`，可选中复制、长路径 `word-break: break-all` 换行）。 |
| `frontend/src/lib/locales/zh-CN.ts`、`frontend/src/lib/locales/en-US.ts` | 新增旧版自定义配置提示、重置按钮文案、重置无障碍名、二次确认弹窗标题/正文/取消/确认按钮文案、重置失败文案、应用级故障兜底文案（当 `source_status.state` 为 `conflict`/`inaccessible`/`missing` 时），以及总览卡悬浮浮层首行标签 `dashboard.groupCostScopeLabel`（「当前范围费用」 / `"Current scope"`）；确认全仓无其他引用后清理已移除控件的旧词条，保证中英文键集严格对齐。 |

### 3.6 测试、浏览器契约、原生验收与文档同步

| 层次 | 关键文件 | 验收要点 |
| --- | --- | --- |
| Rust 核心单测（精确十进制、原文本解析、边界、CCS 补齐与内存预算） | `crates/tokenscope-core/src/bigint.rs`、`decimal.rs`、`openrouter.rs`、`modelsdev.rs`、`pricing.rs`、`pricing/rollup.rs`、`import/ccs.rs`、`history.rs`、`aggregate.rs`、`report.rs`、`query.rs`、`settings.rs`、`persistent_format.rs`、`crates/tokenscope-core/tests/query_memory_budget.rs` | 1. **原文本直入 `Decimal`（无 `f64`）**：分别经 `openrouter::sync_with_body_for_tests`、`modelsdev::sync_with_body_for_tests` 与 `Pricing::load`（真实 `pricing.toml`）加载裸数字 `0.1234567890123456789` 与字符串 `"0.1234567890123456789"`，断言两者完全相等；同时加载相邻 19 位长小数 `0.1234567890123456789` 与 `0.1234567890123456790`，断言候选比价精确区分两者；OpenRouter `"0.00000014"` 换算 USD/1M 得精确 `"0.14"`；`pricing.toml` 单条 `nan`/`inf`/负值仍逐条拒绝不拖垮其余条目；`v11` 索引拒读重建为 `v12`。<br>2. **顺序无关的数值上限**：用三个正数 `[5e1000, 5e1000, 1e1000]`（超输出上限 `1000`）与 `[5e999, 5e999, 1e999]`（界内，和 `1.1e1000`）遍历全部 3 种排列与不同分组拆分，断言成败完全一致且成功时结果逐位相同；`0.1 + 0.2 == "0.3"`、`33088.994 + 12144.004 == "45232.998"`、`BigRat` 线性规划精确求解（含 `1/3` 顶点）与 `F04` 边界溢出。<br>3. **升级重导 CCS 日汇总不变量**：从 v0.10.2 形态库出发（预置 `source_cost_usd = "12144.004567890124"`、`import_run_id = run_1`、`T1`），在 `T_mid` 插入一条原生请求，于 `T2` 重导原 CCS 源（`"12144.004567890123456789"`）：断言预览 `rollups_unchanged == 1, rollups_conflicting == 0`；提交后 `source_cost_usd` 补齐为 `"12144.004567890123456789"`、**`import_run_id` 仍为 `run_1`**、汇总请求数与四桶用量完整保留 `T_mid` 请求不变；再重导一次幂等 `changed = false`。<br>4. **256 MiB 保留预算全覆盖**：构造长系数 `Decimal` 单价、长系数 CCS `source_cost_usd` 与首次翻页触发的 `DrillRollupRow::cost` 堆分配，验证 `pricing.retained_bytes()`、`snapshot_retained_bytes()` 与首次翻页追记均准确计账；小预算注入下首次翻页超限时明确报错且不留未记账缓存，会话释放后全局 `quota.used` 归零。<br>5. **统一故障判定（`source_status_with`）**：覆盖（a）Claude 目录联接认领 Antigravity 唯一转写文件 → 双方/受影响应用均输出 `conflict` 状态与故障诊断；（b）旧版未迁移显式 `dir` 缺失 → 输出 `missing` 与诊断；（c）`CODEX_HOME` 有 `sessions` 仅缺 `archived_sessions` → 不报缺失故障。<br>6. **共同同意修订 6**：`settings.rs` 断言修订 5 旧同意触发重新询问、修订 6 双字段写入通过。 |
| Rust 壳单测（来源重置与隐私门禁） | `src-tauri/src/commands.rs`、`src-tauri/src/privacy.rs` | 1. 五应用 `source_paths_reset_default_impl` 隔离测试：预置五个应用不同的 `enabled`（含 `true`/`false` 混合）及自定义 `auto_discover = false`、`excluded_auto_paths`、`additional_paths`（另测旧版 v1 `dir`），逐个重置后重读临时 `settings.toml`，断言仅目标应用恢复默认、目标应用 `enabled` 保持不变、其余 4 个应用逐字段不变、历史库不删数。<br>2. 隐私门禁单测确认 `source_paths_reset_default` 在未同意修订 6 前（含仅有修订 5 旧同意）一律被拒绝，且 `privacy_accept` 落盘修订 6。 |
| 前端 Vitest（数据源、跨页故障与词条） | `frontend/src/views/Settings.test.ts`、`frontend/src/lib/locales.test.ts` | 1. 默认配置下「数据源」区顶部为「自动读取间隔」、其下仅渲染 5 个应用名 + 5 个总开关；断言顺序（自动读取间隔在首个应用之上）且无「自动发现」、无路径文本、无应用简短说明、无输入框、无「添加」、无「重置为默认」。<br>2. 四种旧自定义配置（`auto_discover: false`、`excluded_auto_paths`、`additional_paths`、旧 `dir`）下仅对应应用展示「重置为默认」；点击先打开 `<NModal>` 确认弹窗，点「取消」/关闭不发 IPC；点击「确认」才调用 `source_paths_reset_default`，成功后关闭弹窗、保留总开关、移除提示并派发 `data-changed`，失败保留错误提示与可重试状态。<br>3. **跨页故障一致回归**：模拟 `source_paths_list` 全返回 `ready` 但 `source_status` 报文件级联接 `conflict`（如 Claude 联接认领 Antigravity 文件），断言设置页在对应应用下仍清晰展示冲突诊断；另验证旧版显式 `dir` 缺失显示故障、`CODEX_HOME` 仅缺单子目录（`source_status` 正常）时不误报；「用量数据 → 技术详情」仍完整列出生效目录。 |
| 前端 Vitest（十进制格式化、浮层与原生校验单测） | `frontend/src/lib/formatMoney.test.ts`、`frontend/src/components/GroupCostBreakdownTooltip.test.ts`、`frontend/src/components/CostCell.test.ts`、`frontend/src/components/SummaryCards.test.ts`、`frontend/src/lib/costBreakdown.test.ts`、`frontend/src/components/EventTable.test.ts`、`frontend/src/lib/viewSnapshot.test.ts`、`frontend/scripts/lib/native-pricing-checks.test.mjs`、`frontend/scripts/lib/native-identity-checks.test.mjs`、`frontend/scripts/lib/native-consent-contracts.test.mjs`、`frontend/scripts/lib/native-ac06-contracts.test.mjs`、`frontend/scripts/lib/native-instance.test.mjs` | 1. `formatMoney` 纯十进制字符串回归：`"0.3"`、`"12144"` → `"$12144"`、`"12144.5"` → `"$12144.5"`（`"exact"` 默认去尾零）、`"45232.998123456789012345"`（超 15 位不截断）、`"1.005"` 在 `"summary"` 下四舍五入为 `"$1.01"`、`"1e-8"` 四场景均清晰非零、`"0"`/`"0.00"`/`"-0"` 为 `"$0.00"`、无效串/`null`/`NaN` 为「未知」。<br>2. 分组/总览浮层回归：`cost_usd = "33088.994"`、`source_cost_usd = "12144.004"`、`total_cost_usd = "45232.998"`，主触发器 `$45233.00`，浮层展示 `$45232.998`、`$33088.994`、`$12144.004`；总览卡浮层首行标签为「当前范围费用」（`"Current scope"`），表格行与日汇总下钻行保持「本行费用」。<br>3. 请求级明细浮层主单元保持 `"request"`，浮层公式小计与估算合计展示精确十进制（去尾零）。<br>4. 视图快照升级至 `v27`，断言忽略 `v26` 旧快照；同步更新原生验收纯逻辑单测（均由 Vitest 执行）至精确十进制字符串、修订 6 文案与新增端口段。 |
| 浏览器 E2E 契约 | `frontend/scripts/check-ui-contracts.mjs`、`frontend/scripts/contracts/interaction-contracts.mjs`、`frontend/scripts/fixtures/ui-contracts.mjs` | 1. 合成 fixture 补齐 `source_paths_reset_default`、`source_status` 诊断、修订 6 隐私政策正文，并将代表性金额用例改为规范十进制字符串。<br>2. 长路径换行检查迁至「用量数据 → 技术详情」的 `.tech-line`（展开技术详情后量测），不再查找已删除的 `#source-add-*` 和 `.source-effective .effective-path`。<br>3. `settings_failure_retry_restores_all_controls` 去掉 `.effective-path` 断言，保留失败态总开关渲染与重试恢复；`source_save_rejected_error_is_row_scoped` 改测总开关保存失败（或重置失败）的错误行级隔离。<br>4. `source_paths_management_contract` 重写为精简后契约：覆盖「自动读取间隔」置顶、默认配置零多余控件、总开关启停持久、含旧自定义配置的 fixture 按需展示「重置为默认」→ 二次确认弹窗（取消保留、确认落盘）→ 重载后持久消失，并覆盖联接冲突在汇总与设置页一致可见。<br>5. 核对并补充 `cost_display_consolidation` 悬停浮层精确十进制与总览卡「当前范围费用」断言。 |
| 原生 WebView2 验收与工作流 | `frontend/scripts/contracts/native-source-paths.mjs`、`frontend/scripts/native-acceptance.mjs`、`frontend/scripts/contracts/native-pricing.mjs`、`frontend/scripts/contracts/native-cache-tiers.mjs`、`frontend/scripts/lib/native-pricing-checks.mjs`、`frontend/scripts/lib/native-identity-checks.mjs`、`frontend/scripts/lib/native-scenario.mjs`、`.github/workflows/ui-e2e.yml` | 1. `native-acceptance.mjs` 受保护 IPC 清单补齐 `source_paths_reset_default`（纳入 `privacy-denied-ipc` 实测）；`combo` 620 DIP 长路径换行量测改为展开「用量数据 → 技术详情」检查 `.tech-line`；原生金额存在性判定兼容十进制字符串（`typeof row.cost_usd === "string"` 且精确大于 0）。<br>2. `native-pricing-checks.mjs` / `native-identity-checks.mjs`、`native-pricing.mjs`、`native-cache-tiers.mjs` 改为直接断言精确十进制字符串（如 `breakdown.cost_usd === "0.0738"`、悬停公式 `["$0.0144", "$0.0224", "$0.001", "$0.036"]`，移除模仿 Rust `f64` 运算次序的容错代码）。<br>3. `ui-source-paths`（`native-source-paths.mjs`）改为验证：预置旧自定义目录配置启动 → 「自动读取间隔」置顶、仅目标应用按需显示「重置为默认」、其余 4 应用极简无路径无说明无按钮 → 点击「重置为默认」弹出二次确认弹窗（先取消不落盘，再确认落盘：保留 `enabled`、清空旧自定义项）且提示消失 → 正常退出重启后持久、默认目录照常采集且历史不重复计数。<br>4. 新增 `privacy-revision5-consent` 原生场景（预置修订 5 旧同意 → 阻断业务读取与 `source_paths_reset_default` 等全部受保护 IPC、拒绝退出不碰业务文件 → 再次启动点击同意写入修订 6 → 业务放行且重启后不复询）。<br>5. **`.github/workflows/ui-e2e.yml` 补齐两项独立步骤**（并同步 `native-instance.test.mjs` 端口表）：新增 `ui-cache-tiers`（`--port 9525`）与 `privacy-revision5-consent`（`--port 9577`），确保本次修改的 `native-cache-tiers.mjs` 与修订 5→6 同意升级均由隔离 Windows runner 实跑验证，无漏检场景。 |
| 合规、设计与协作文档 | `docs/privacy.md`、`README.md`、`DESIGN.md`、`docs/stats-semantics.md`、`CLAUDE.md` | 1. `docs/privacy.md` 更新来源控制表述并升至共同同意修订 6。<br>2. `README.md`（第 33、53 行）与 `DESIGN.md`（第 376 行）同步更新为「数据源」精简形态（顶置自动读取间隔 + 5 应用总开关 + 历史自定义配置按需弹窗重置 + 复用后端统一故障诊断）。<br>3. `docs/stats-semantics.md` 同步更新来源管理 UI 表述、全链路十进制精确计费口径（原始文本解析、三层数值上限、CCS 旧 `f64` 精度静默补齐、256 MiB 保留预算覆盖）、IPC 规范十进制字符串契约、主界面 half-up vs 悬浮详情去尾零展示，以及 `INDEX_VERSION = 12` / `SNAPSHOT_VERSION = 27`。<br>4. `CLAUDE.md` 同步更新「来源目录」与精确十进制费用契约。 |

## 4. 验证门禁与实施顺序

1. **先红后绿**：先在 Rust（`decimal` / 原始文本解析 / 顺序无关上限 / CCS 升级重导 / 256 MiB 预算 / `source_status_with` 联接冲突 / `commands` / `privacy` 修订 6）与 Vitest（`formatMoney` / `GroupCostBreakdownTooltip` / `SummaryCards` / `costBreakdown` / `Settings`）补齐核心回归用例，确认旧实现下失败，再分层落地实现并验证通过。建议按「① `bigint` + `decimal` + `BigRat` 与三层数值上限 → ② JSON `RawValue` / TOML `Spanned` 价格源 + 计价 + 日汇总 + CCS 补齐 + 聚合 + 256 MiB 预算 + 统一故障诊断 → ③ 前端十进制格式化 + 浮层 + 快照 v27 + 验收脚本更新 → ④ 隐私政策修订 6 + 来源重置命令 + 设置页精简 UI + E2E / 原生验收与工作流更新」四步依次收口。
2. **完整本地验证（串行执行，禁止并行两套 Cargo）**：
   - `cargo fmt --all -- --check`
   - `cargo clippy --locked --workspace --all-targets -- -D warnings`
   - `python -B scripts/run_rust_tests.py -- cargo test --locked --workspace`
   - `cargo clippy --locked --workspace --all-targets --features acceptance -- -D warnings`
   - `python -B scripts/run_rust_tests.py -- cargo test --locked --workspace --features acceptance`
   - `pnpm --dir frontend typecheck`、`pnpm --dir frontend format:check`、`pnpm --dir frontend test`、`pnpm --dir frontend build`、`pnpm --dir frontend test:e2e`
   - 专项复核原生验收纯逻辑契约（Vitest，非 `node --test`）：`pnpm --dir frontend exec vitest run scripts/lib/native-pricing-checks.test.mjs scripts/lib/native-identity-checks.test.mjs scripts/lib/native-consent-contracts.test.mjs scripts/lib/native-ac06-contracts.test.mjs scripts/lib/native-instance.test.mjs`
   - `python -B scripts/build_inputs.py --check`、`python -B scripts/check_node_syntax.py`
   - **隔离 Windows 原生实跑**：构建受控 acceptance 产物（`./scripts/record-acceptance-build.ps1`）后，在本机隔离根下至少实跑 `ui-cache-tiers`（`--port 9525`）、`ui-source-paths`（`--port 9455`）、`ui-pricing`（`--port 9520`）、`privacy-denied-ipc`（`--port 9533`）与 `privacy-revision5-consent`（`--port 9577`），并在 PR 的 `Native UI E2E` 作业全量通过（含已加入工作流的 `ui-cache-tiers` 与 `privacy-revision5-consent`）。
3. **分支与版本边界**：
   - 实施分支从最新 `origin/main`（`v0.10.2`）切出（如 `feat/simplify-source-settings`）。
   - 代码与测试验收通过后，再按 `CLAUDE.md` 流程登记 `v0.10.2` 升级基线、执行版本递增（验证 `scripts/bump_version.py` 通过修订 6 检查）并提 PR；方案审阅阶段不提前分配版本号。

## 5. 已确认决策

1. **悬浮详情精确金额展示**：默认去尾零显示（例如 `"12144"` → `$12144`、`"12144.5"` → `$12144.5`、`"45232.998"` → `$45232.998`，与单价 `"unit"` 口径一致，不做人工补零；`"0"` 保持 `$0.00`）。
2. **「重置为默认」交互**：点击后弹出 `<NModal>` 二次确认弹窗，确认后才执行重置并落盘（保留总开关与全部历史用量、不影响其他应用）。
3. **「自动读取间隔」位置**：移至「数据源」卡片顶部（位于 5 个应用总开关行之上）。
4. **总览卡悬浮浮层首行标签**：改为「当前范围费用」（英文 `"Current scope"`）；聚合表行与 CCS 日汇总下钻行保持「本行费用」。
5. **隐私政策与同意修订**：因移除设置页逐目录增删/启停入口，同步修订 `docs/privacy.md` 并将共同同意修订号递增为 `6`（旧修订 1–5 同意失效并经门禁重签）。

## 6. 实施与本地证据

- 来源卡片只提供读取间隔和五个应用总开关。旧配置仅在目标应用露出确认重置，保留现有总开关、其他应用配置和用量历史。设置与总览共用故障诊断，完整生效路径保留在「用量数据 → 技术详情」。原生回归按稳定行 ID 和四桶核对重置前后的同一请求。
- 金额从输入到 IPC 保持十进制精度。价格索引重建为 v12，视图快照重建为 v27；历史库与设置格式仍为 v6 / v4。精度重导保留原覆盖边界，首次下钻仅在预算允许后缓存费用，释放查询即归还额度。
- 本地通过两套 Rust Clippy 与全量测试（默认 1,233 项、Acceptance 1,254 项）、前端 1,375 项 Vitest、17 条真实浏览器契约和 4 个基线场景。五个原生脚本逻辑测试套件 209 项通过。未在当前账户启动原生应用，完整 WebView2 验收由隔离 Windows Runner 执行，不读取本机真实来源和历史。
- 发布准备为 `0.10.2 → 0.11.0`（minor）。`v0.10.2` 实际资产已校验并登记。选点保留 7 个起点（0.1.0、0.4.0、0.5.9、0.5.13、0.6.0、0.9.10、0.10.2），各执行 `present` / `deleted`，共 14 组单跳。

## 7. PR #90 复审修订

- CCS 的浮点舍入比较仅适用于关联到已知旧导入批次（修订 1 或 2）、尚未确认精度的同一行；没有可靠批次身份不套用兼容规则。首次补齐或重新读到完全相等的精确金额即原子确认，以后同舍入结果的真实改价仍按冲突处理，尊重「保留现有值」。不改变原 `import_run_id`、日行修订或覆盖边界，也不迁移历史库。
- 新同步报价、历史快照、派生索引和 CCS 源金额使用各自的读取范围。回归覆盖旧快照与 CCS 的 `1e-309`、OpenRouter 换算的 `1e311` 离线重读和 TOML 的 `0x10`。分档阈值直接验证原始 JSON 数字，拒绝舍入才成为整数的值以及 models.dev 的 `size + 1` 溢出。
- 普通原生夹具在首写前读取受测源码的共同同意修订，同时填充隐私政策和用户协议两个字段。修订 5 重签场景仍显式写入旧值。设置页现有总开关和重置成功均刷新所有应用的来源状态，以留在同页停用、启用和重置时双方故障提示的变化锁定行为。
- 查询预算补覆盖多个长模型名的覆盖桶，同时核对每桶三个字符串、覆盖诊断的 token 分片、冲突类型和提示文字。发行版本、共同同意修订及升级矩阵保持不变。

## 8. 第二轮复审修订

- 外置 `pricing.toml` 与 CCS 兼容旧版可读的非零次正规量级，新同步报价的输入范围不变。models.dev 先筛选分档类型、有效边界和重复项，再校验参与计价的费率；不参与的分档不会连带拒绝有效基础价。
- 设置页取得首份有效配置前不接受应用开关写入，避免晚到读取作废后丢失其他应用的停用和旧自定义配置。来源状态携带故障类型、路径及必要的冲突对端路径，汇总和设置共用本地化文案，标题保留应用名。
- 新建设置模板改为说明应用总开关和旧配置重置，兼容已有目录字段，不再指向已移除的界面控件。
