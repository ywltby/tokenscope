# 官方渠道优先计价

## 1. 用户确认与目标

2026-12-07 用户明确要求直接调整规则：优先使用官方渠道；找不到官方渠道，或无法判断哪个渠道是官方时，使用价格最高的渠道。本计划记录已获授权的实现范围，不增加二次批准步骤。

目标是在既有模型匹配阶段内先选择已确认的官方报价，避免陌生渠道仅因报价更高就覆盖官方。估算仍是参考费用，不代表请求的实际路由或供应商账单。

## 2. 根因与不变量

- 改动前 `internal/core/pricing/pricing.go` 按模型 ID 末段收集同阶段候选，完整候选优先，再逐请求选择最高费用；渠道前缀不作为优先级。`models.dev` 同时收录原厂与第三方，因此数据源优先级不能代替官方渠道判定。
- 保留 ASCII 等价归一、完整匹配、变体回退、分隔符边界前缀回退的阶段顺序。官方优先不能跨阶段覆盖更精确的版本或 `:free` 等变体。
- 计价识别独立于展示目录、统计分组键、请求身份与 CCS 覆盖键。仅名称相似、统计合并、OpenRouter 作者命名空间都不证明官方渠道身份。
- 先筛官方池；池内仍按完整性、请求条件下的费用、稳定决胜顺序选择。存在官方候选但缺价时，保留未知、线上缓存按 0 估算与写入分档估算标志，不借用第三方单价，不让第三方完整候选挤掉官方。
- 无可确认官方候选时，保留全部同阶段候选，沿用完整候选优先、最高费用回退。外置 TOML 保持普通独立候选，不新增用户账单覆盖模式。
- 所有金额与费率继续使用精确十进制；日汇总只采用可证明费率，不按日总量假造逐请求择价。
- 不新增联网价格源、编译期价格或设置开关；不扩展模型别名规则、provider 快照格式或模型统计分组。

## 3. 实现步骤

### P1：回归与官方渠道识别

文件：`internal/core/pricing/official_test.go`、`internal/core/pricing/official.go`（最终文件名以实现为准）。

1. 先写最小失败用例：同模型有较便宜的官方报价和更贵的第三方报价，预期选择官方；覆盖官方缺价而第三方完整的情况。
2. 用 `python -B scripts/run_go_tests.py ./internal/core/pricing` 运行并记录预期失败。
3. 实现独立的官方识别表：要求来源为 models.dev、渠道 ID 为经核实的原厂 API provider，模型属于该渠道对应的模型族；未知组合不提升权威。具体规则与公开来源证据随实现登记。
4. OpenRouter 及外置报价不因 ID 带 `openai/`、`anthropic/` 等作者名就被视作原厂报价。

公开目录核对来源：[models.dev API](https://models.dev/api.json) 与 [models.dev provider 定义](https://github.com/anomalyco/models.dev/tree/dev/providers)（2026-12-07）。首批规则如下，仅声明渠道归属，不内置单价：

| models.dev provider | 可确认的模型族 |
| --- | --- |
| `openai` | `gpt`、`o1`、`o3`、`o4`，以及精确 `chat-latest` |
| `anthropic` | `claude` |
| `google` | `gemini`、`gemma` |
| `google-vertex` | `gemini` |
| `xai` | `grok` |
| `deepseek` | `deepseek` |
| `moonshotai`、`moonshotai-cn` | `kimi`、`moonshot` |
| `minimax`、`minimax-cn` | `minimax` |
| `zhipuai`、`zai` | `glm` |
| `alibaba`、`alibaba-cn` | `qwen` |

provider namespace 精确核对；模型族在 ASCII 等价归一后仍要求分隔符边界或后接数字，不使用任意文本前缀。`coding-plan` / `token-plan` 渠道不提升为官方；阿里托管 DeepSeek/GLM、Vertex 托管 Claude 等组合也不因 provider 在表中而获得官方身份。未列入规则的原厂或模型族按未知官方身份处理，进入既有最高费用回退。

### P2：共用候选筛选与诊断

文件：`internal/core/pricing/pricing.go`、`rollup.go`、`lookup.go`、`public.go`、`internal/ui/views/dashboard_tables.go` 与双语资源。

1. 在既有匹配阶段选出候选后统一筛选：有已确认官方候选即只保留官方，否则保留原池。
2. `Estimate`、`EstimateRollup`、静态 `Lookup` 与 `HasResolvableRates` 使用一致的候选筛选；比较表仍保留所有来源报价。
3. 明细新增 `matched.official`：官方池为 `true`，最高费用回退为 `false`（JSON 省略默认值，保留原无官方结果结构）；现有 `reason` 继续解释池内的完整/部分最高费用选择，不把“缺价”误写成“没有官方”。候选完整性计数以入选池为准，因官方优先排除的第三方不混入缺价排除计数。
4. 请求与日汇总共用官方优先边界；日汇总仍逐场景证明费率，不放宽未知判定。
5. 原生费用说明使用本地化文案：“官方渠道参考价”或“未确认可用官方渠道，按最高费用估算”，不直接展示内部 `reason` 值。

### P3：缓存与规范

文件：`internal/core/pricing/version.go`、索引恢复测试、`CLAUDE.md`、`README.md`、`docs/stats-semantics.md`、本计划与总账。

1. 价格索引 v12 → v13，旧索引从现有本地价格快照离线重建，不要求重新同步网络，不修改历史用量或设置。
2. 冷加载、内存缓存、磁盘索引恢复都遵守相同的官方筛选与诊断。
3. 更新现行计费规范；历史计划中的旧最高价结论保留历史语境。
4. 产品版本遵循当前分支与基线的版本工具规则，不手改版本，也不把本次实现当作已发布或已安装。

## 4. 验收矩阵

| 场景 | 预期 |
| --- | --- |
| 同模型官方更便宜、第三方更贵 | 选择官方，`matched.official = true` |
| 官方有缺价、第三方价格完整 | 仍选择官方，准确披露缺价/估算状态 |
| 多个已确认官方候选 | 官方池内按完整性、最高费用、稳定顺序决胜 |
| 官方未收录或渠道身份未知 | 保留原完整候选优先与最高费用算法，`matched.official = false` |
| OpenRouter/外置条目使用原厂作者前缀 | 不凭前缀获得官方优先级 |
| 官方渠道列出不属于其模型族的条目 | 不判为官方 |
| 官方只有短前缀、第三方已有精确版本/变体 | 保持更精确的匹配阶段，官方不能跨阶段抢占 |
| 同一请求冷加载、缓存命中、索引恢复 | 金额、来源、选择策略一致 |
| 请求明细与可证明的日汇总 | 共用官方优先；日汇总未知边界不放宽 |
| 展示名/统计别名变化 | 不改变本规则的定价身份依据 |
| 候选输入顺序变化、显式零价格 | 稳定选择，保留合法零价 |

定向验证通过后运行受影响核心集成测试、格式检查与仓库提交门禁。测试只使用合成数据和隔离路径，不读真实用户业务数据。

## 5. 证据与状态

- 调查基线：原实现 `python -B scripts/run_go_tests.py ./internal/core/pricing` 通过，包耗时 20.768s，临时根已核实送入 Windows 回收站。既有测试确认多渠道保留且选择最高费用是原设计。
- 新规则回归已取得红灯：合成官方报价 18 被第三方 190 压过；缺价官方已知费用 2 被完整第三方 31 压过；缓存重启场景官方 2 被第三方 20 压过。以上是失败用例的预期金额与原实现实测，非真实账单。
- 核心绿灯：`python -B scripts/run_go_tests.py ./internal/core/pricing ./internal/core/persistentformat` 通过；追加官方上下文分段与日汇总不可证明费率的对照后，pricing 包再次通过（25.868s）。覆盖首批渠道及反例、区域官方候选、显式零价、缺价不借用、版本/变体边界、离线索引恢复与可计价状态。
- UI 官方/回退说明的五个中英文子用例先红后绿；独立复核另发现旧 UI 缺少缓存按 0 估算披露，新增假定零价与显式零价对照后补齐说明。完整 UI、集成与原生验收结果待下方记录。
- 版本工具在 fetch 最新 main 后核验：main 为 `0.12.0`，当前 PR 已取 `0.12.1`，本批补修保留版本号并用 `bump_version.py --bump patch` 更新发布摘要；没有再递增同一 PR 的版本。
- 当前状态：实现与本地门禁已验证。原生首轮失败保留，指纹误报定因后独立重验通过（见 §7）。远端必需检查、安装升级验收、合并与发布不由本地证据证明。

## 6. 最终验证（2026-12-07 至 12-08）

- 新增官方优先、最高费用回退、缺失缓存价披露的核心与 UI 回归均先红后绿；UI 共覆盖五个官方/回退说明子用例和八个假定零价/显式零价对照子用例。
- E2E 价格夹具保留官方 Claude，另增独立 `highest-fallback-probe`：原先 Claude 预期 `0.0738` 的测试实际变为官方 `0.024125` 后，更新为官方依据断言；新增 fallback 请求继续精确核验 `0.0738`、三来源择价、`same_as_input` 以及排除缺价 `999` 候选，不减少原来的强断言。pricing 夹具 18→19 请求、每价格源 2→3 条。
- 七套离线金标只新增 43 对具体 JSON Pointer 的 `rules:12`→`rules:13` 完整字符串批准差异；原 59 对批准差异、所有输入与 Rust 基准输出保持原样，比较器不改。独立复核逐对确认只变规则版本，并核对清单 SHA-256。统计分组集成用例的 DeepSeek 请求改用官方 input 1/output 2 的精确费用，同时增加官方来源断言，原 CCS 来源金额、身份、分组和覆盖断言保留。
- 首轮完整提交门禁因命令行 `TestPersistentFormatOutput` 仍预期索引 v12 而失败；已同步其预期为 v13。原日志保留为 `qa-artifacts/official-pricing-20261207-full-gate.log`。
- 最终 `python -B scripts/pre_commit_checks.py` **退出码 0**，日志为 `qa-artifacts/official-pricing-20261207-full-gate-final.log`：444 项 Python 测试、PowerShell 契约、Go 格式、两模式 vet/build、SQL、181 条翻译与构建输入清单通过；普通、验收、竞态、验收竞态四轮全量测试全部通过。四轮隔离临时根分别为 `tokenscope-go-yn13w3qe`、`tokenscope-go-rqpoyr0j`、`tokenscope-go-q1p8ry9m`、`tokenscope-go-nlgtb1mu`，均核实 Windows 回收站条目。
- 最终门禁是代码、构建与隔离测试证据，不将它等同于原生整轮验收或远端 `gate` / `native-ui`。

## 7. 原生保护检查首次失败与修复验证

- 受控构建记录：`qa-artifacts/official-pricing-20261207-build/build-record.json`；验收 EXE SHA-256 为 `59f65b5c5112b6fef431b3f825be41fde855ddb49aafb178f1b0c1f1fffabbc4`，基于 `42e5b70549e34b55ffc4e83769cc088f96f73535` 加本轮未提交改动，不冒充干净提交产物。
- 原生首轮执行：`go run ./cmd/native-acceptance --scenario ui-pricing --build-record qa-artifacts/official-pricing-20261207-build/build-record.json --out qa-artifacts/official-pricing-20261207-native`。官方 `0.024125`、最高费用回退 `0.0738`、档位、峰谷、同输入价、缺价排除、离线重启及设置行为断言均通过，截图与逐项公式在该目录保存。
- **整轮结果仍为失败**：子场景、主场景和套件最终检查均发现同一匿名条目的 `metadata` 差异，没有 `content`、`added` 或 `removed` 差异。前摘要 `f23fd2663a698b89cb59d7ac40ac8f0e62cb6d29d724ac513af231f9c30fa7a0`，后摘要 `797a6079b874de9a3f28c16774b79e35ed83037ca11ce45285e1e5842f01abae`；匿名标识 `aee5dac8b06a0727ac9d216da51dd14a` 仅在本次运行内可关联，不保存反查密钥。
- 主/子夹具现归档于 `qa-artifacts/retained/e-1787226888`、`qa-artifacts/retained/e-2500009266`（原路径 `target/_g/e-1787226888`、`target/_g/e-2500009266`，2026-12-09 同盘移入，NTFS 身份不变、原始 `cleanup.json` 未改写），均按失败保留，收据为 `retained`，不清理也不重跑碰绿。隔离 trace 的路径字段全部指向各自原夹具路径；三次验收进程均退出码 0。
- 只读系统记录调查：当前保护树 125 个条目；USN 共 353,996 条、坏行 0，实际覆盖北京时间 12-07 19:50:20–23:36:13，本次 23:30–23:33 窗口 5,603 条记录，保护树匹配 0。同窗口 154 条进程创建记录中的三个 TokenScope PID 均与本次驱动记录一致。脱敏 USN 汇总在 `qa-artifacts/official-pricing-20261207-native/usn-readonly-summary.json`，注明它是本次工具输出汇总，不是逐条原始日志。
- 首轮系统记录未定位字段。后续只读取证以单个 Windows 目录的大小字段变化精确重建两份完整摘要，确认这是验收指纹误报。修复只归一 Windows 未定义的目录大小，保留目录时间、模式和普通文件的真实大小、内容及增删检查。原证据未改判，也未套用旧 P1 的放行。详见[指纹审计](../audits/2026-12-08-native-fingerprint-directory-size.md)。
- 复用同一受控应用 EXE，以修复后的驱动在 `qa-artifacts/official-pricing-20261208-native-fixed/` 独立执行 `ui-pricing`。命令退出码为 `0`，场景及两个子场景通过，完成 6 项交互契约，真实数据保护指纹前后一致，三个隔离根均核实送入回收站。该结果只覆盖选定价格场景。
