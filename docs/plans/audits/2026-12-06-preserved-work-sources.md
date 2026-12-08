# 保留分支与工作树整合来源台账

审查基线：`main` 的 `c0a7083`。用户于 2026-12-06 要求将所有有效内容整合到主工作树的新分支 `fix/integrate-preserved-work`。实施及验证状态见[本轮计划](../active/2026-12-06-preserved-work-integration.md)。原工作树没有编辑；原始补丁和未跟踪文件已保存在本机 Git 元数据目录的独立备份中。

## 分支内容

| 来源 | 有效内容与处理 |
|---|---|
| `fix/collect-interval-refresh` 的 `7573df3`、`d54f6f5`、`c36a746`、`43e6b65` | 将保存后刷新、失败补读、过期回滚基线下最终选择仍需保存、同值重选不清错四项行为迁入 `internal/app/controller/settings.go`，回归在 `collect_interval_test.go`。不恢复旧 Vue 文件 |
| `fix/test-temp-cleanup` 的 `54167be`、`42214e0`、`69fb7d3`、`14ac903` | 保留成功后回收、失败及待验留存、目录身份检查与 Shell 交接保护的要求；迁入现有 Python 回收器及 Go 原生验收。旧随机暂存改名方案与现行约定冲突，不照搬；不增加永久删除后备路径 |
| 同分支 `a485403` | “自动清理历史库纠错备份”恢复到常设整合计划 §6；保留数量和期限仍未定，本轮不新增自动删除行为 |
| 同分支 `18130f7`、`3ca4966`、`ad22704`、`04236ed`、`2fcae3f`、`7ba2024` | 最终 1585 行迁移定稿及审查历史恢复到 [partial 归档](../archive/partial/2026-12-03-migrate-go-mygo.md)，添加归档状态，旧链接固定到原提交 |
| `docs/roadmap-v071` 的 `e389dfd` | v0.7.1 发布/CI/Native 运行记录恢复到计划总账；修复验收收口文档中的 BEL/CR 损坏。其余旧版“当前状态”、旧工具命令及任务搬移已被当前 Go 总账取代。安装包哈希/构建提交已在 `scripts/fixtures/upgrade_baselines.json`，不重复登记 |

## 未提交工作树逐项核对

### `ts-nm04-8d5687af`

| 源文件 | 有效内容 | 主线承接与本轮处理 |
|---|---|---|
| `crates/tokenscope-core/src/history.rs` | 四桶代表与模型证据独立选择；同文件重读缺模型不撤销已确认模型；无当前证据保留历史已确认模型；模型纠错与来源登记同事务 | `internal/core/history/observations.go`、`observations_test.go`、`source_files_test.go` 已承接。补文件移位后新模型证据纠正，以及根登记失败后关闭重开仍保持原事实的组合回归 |
| `nm04-history.patch` | 上行的补丁副本 | 与工作树完整 diff 一致，没有额外逻辑；不将补丁副本作为产品文件入库 |

### `ts-nm-history-review-9c37364a`

| 源文件 | 有效内容 | 主线承接与本轮处理 |
|---|---|---|
| `crates/tokenscope-core/src/history.rs` | 拒绝旧角色/空身份污染的模型证据，热重播修复旧脏模型 | `internal/core/history/observations.go` 已承接；补 NM05 五种历史污染值的真实库热重播矩阵 |
| `crates/tokenscope-core/src/source/antigravity_cli.rs` | 角色/模式名不借用或污染已选模型，模式清上下文，合法模型保留原拼写 | `internal/core/source/antigravity/transcript.go` 与 `transcript_test.go` 已覆盖，无缺失产品改动 |
| `crates/tokenscope-core/src/source/antigravity_cli/native_models.rs` | 字段 21 无效时回退字段 19 | `internal/core/source/antigravity/native_models.go` 已承接 |
| `crates/tokenscope-core/src/source/antigravity_cli/native_models_tests.rs` | `provider/---`、`provider/_._` 等非法模型的回退反例 | `native_models_test.go` 已有相应用例，不重复添加 |
| `nm-history-hot-repair.patch` | 本工作树 `history.rs` 的补丁副本 | 与对应文件 diff 一致，不含另外三个文件的独立内容，不重复入库 |

### `ts-peer-witness-09c0f754`

| 源文件 | 有效内容 | 主线承接与本轮处理 |
|---|---|---|
| `crates/tokenscope-core/src/source/mod.rs` | 目录访问按应用去重、跨应用仍提交同物理文件认领；链接目标类型参与旧拓扑缓存见证 | `internal/core/source/discovery/ledger.go`、`ledger_test.go` 和 `internal/core/report/source_status_test.go` 已覆盖认领。当前 `report/collect.go` 每轮重新枚举链接与目标类型，没有旧拓扑缓存；不恢复缓存见证结构 |

以上三处工作树新增的八个 Rust 测试在主线祖先 `v0.11.0`（`566b266`）中已存在；七个函数体去除空白完全一致，另一例仅 clone 数组改为 slice 引用。它们属于已合入历史的工作树残留，本轮恢复的是迁移后缺少的组合回归，不重复合并旧产品代码。

### `ts-ag06-2da8c8f1`

| 源文件 | 有效内容 | 主线承接与本轮处理 |
|---|---|---|
| `frontend/scripts/contracts/native-identity.mjs` | 21 条总请求、跨应用共享项目 14 条、第五来源筛选、模型/未知项目下钻、来源读取隔离 | `internal/e2e/scenarios_identity.go` 已承接，补真实 Go 查询结果的精确金额和四桶断言 |
| `frontend/scripts/contracts/native-source-paths.mjs` | Antigravity 默认启用且生效目录位于隔离根，重启后保持 | 增强 `internal/e2e/scenarios_ui_sources.go` 的重启前后状态/实际目录检查，沿用当前五开关设置界面 |
| `frontend/scripts/lib/native-identity-checks.mjs` | 五条事实逐字段、四桶 110/38/5/26、未知费用及分项为 nil、未知项目不伪造 cwd | 现有 `scenarios_identity.go` 已有事实核对；本轮补对应完整 Go 夹具回归与费用断言 |
| `frontend/scripts/lib/native-identity-checks.test.mjs` | 错误模型、unknown 伪造零费用、项目和四桶的反证 | 落到真实 Go 查询结果的行为断言，不复制已淘汰的 JS 判定器 |
| `frontend/scripts/lib/native-unified.mjs` | 第五应用显示名 | `internal/ui/views/dashboard.go` 已显示 `Antigravity CLI`，已有五应用展示测试 |
| `frontend/scripts/lib/native-unified.test.mjs` | 应用名与 FRESH 四桶显示 | UI 名称已有覆盖，原 DOM matcher 不适用于原生 UI；具体合成样本由本轮身份回归承接 |
| `frontend/scripts/native-acceptance.mjs` | 新夹具只用于身份/来源管理，价格和 CCS 基线不变 | `writeIdentityFixture(root, true/false)` 已隔离两种 profile |
| `scripts/prepare-native-acceptance.ps1` | 三份转写、工作区摘要库、`provider/unknown` 诱饵价格、路径保护 | `internal/e2e/scenarios_identity_fixtures.go` 和 `internal/core/acceptance` 已承接，不恢复旧入口 |
| `scripts/test_acceptance_unified_profile.py` | 新旧 profile 分离、schema/记录/价格核对 | 增强现有 `scenarios_identity_test.go`；保留 CCS/价格场景的旧 profile |
| `scripts/make_antigravity_workspace_fixture.py` | main/child 两条合成 workspace 映射 | `writeBusinessAntigravity` 已建立同 schema、相同两条映射；未映射会话保持未知，不重复添加脚本 |

该工作树均为验收代码或手写合成夹具，不包含需搬入的真实会话日志。当前 Go 预检仍保护真实 profile、业务/来源目录、链接及其包含关系。

### `target/sr`

| 源文件 | 有效内容 | 主线承接与本轮处理 |
|---|---|---|
| `crates/tokenscope-core/tests/ccs_decimal_reimport.rs` | 旧浮点舍入文本可原位补精度但不移动导入覆盖边界；真精确变化仍冲突；来源请求费精确保存 | `history/correction_test.go`、`ccsimport/request_test.go` 和 `integration_test/port_ccs_decimal_rounds_test.go` 已有分层覆盖。本轮补 exact→旧 rounded→预览/提交修复→汇总 11 请求及 1200/120/240/360 四桶→再次导入 generation 不变的端到端组合 |

## 其他工作树与边界

- `target/collect-interval-refresh` 干净，内容已按对应分支纳入。
- `target/ss` 干净，其原 HEAD `6d5db75` 是主线祖先，无额外内容。
- 失效 `tokenscope-ag05-30aa195510/repo` 路径不存在；其 HEAD `a7081ea` 已在主线，不能声称恢复不存在的未提交文件。
- 五个分离 HEAD 工作树的修改及未跟踪文件已完整备份。本轮不搬入依赖缓存、构建产物、临时补丁副本或旧验收输出；这类文件不能代替当前回归或原生运行证据。
