# Claude Code、DeepSeek Harness 与 CCS 请求设置

2026-12-26 · 已实施，待发布 · 基线 `1f600a2`

## 目标与不变量

在请求明细的原始模型 ID 上复用现有悬浮提示。Claude Code 展示已记录的速度档位和思考等级，DeepSeek Harness 展示已记录的思考等级。CCS 手动导入时同步可核实的请求设置。

- 原始模型 ID、身份和别名、请求数、四桶用量、时间、项目、费用与分组口径不变。字段只用于请求明细和无障碍说明，不增加列、徽标或页面说明。
- 不根据当前配置、吞吐量、Token 数、模型名字、价格或倍率推算。缺失或非法值留空，不丢弃有效用量，不将未知解释为 Standard 或关闭思考。
- 沿用[已确认的 CCS 范围](../../../stats-semantics.md)和手动预览、确认流程。只补充 Claude Code，其他应用仍由原生来源采集。应用启动和重扫不访问 CCS 库。旧库缺少新列时照常导入，日汇总不填请求设置。

## 实施步骤

1. **先写合成回归样例。** 覆盖 Claude 流式分块、子代理、重复与冲突副本，DeepSeek Harness 配置切换、压缩、继承边界与重试，CCS 新旧表、同请求重导、代理与会话去重、导入顺序和字段冲突。核对补全前后的身份、用量、费用和分组。
2. **通用请求设置。** 将 Codex 专属的速度与等级结构推广到请求级别。沿用历史库升级前备份，迁移 v13 已有 Codex 设置，保留旧数据和索引。同步历史库 SQL、sqlc、持久格式检查、采集与查询。设置变化刷新查询快照，重复扫描不改写未变化的事实。
3. **Claude Code。** 从助手消息的 `message.usage.speed` 读取 `fast` 或 `standard`。思考等级优先取该轮有效的 `perTurnEffort`，其次取 `effort`。同一请求合法流式块可补缺，保留原有终值裁决和副本身份。不把等级解释为思考开关。
4. **DeepSeek Harness。** 按日志顺序跟踪 `request/header` 的 `data.header.config.reasoningEffort`。完整快照缺值时清空，压缩摘要没有独立证据时留空。按实际请求保存，重试、同槽位副本、零值撤销和再次恢复时，等级跟随最终采用的用量记录。
5. **CCS。** 只读适配 `proxy_request_logs.reasoning_effort` 和 `pricing_tier` 可选列。按已核实的字段语义处理，CCS 的 Codex 加价标记、长上下文和峰谷标记都不能作为 Claude 的速度证据。代理与会话去重时只允许同一请求的可靠证据补缺，原生记录优先。手动重导可补旧明细，预览与提交一致，不重复记账，不恢复已清理的明细或改变日汇总覆盖边界。
6. **历史与界面。** 仅提升 Claude Code、DeepSeek Harness 的文件解析修订，下一次正常采集自动重扫仍可读取的已启用来源。删除或停用来源时保留既有记录。悬浮提示中英双语，未知项隐藏，保留复制、分页和下钻。同步界面、统计口径、隐私说明及计划总账。

## 验收

- 合成 v13 升级、旧文件重扫、重启缓存、重复导入、来源删除和中断重试。Codex 原有档位、请求行及费用保持不变。
- 核对原生窗口悬停、移开、复制和无障碍说明，验证导入预览及重新打开历史后的显示。使用隔离合成数据，不读取真实会话、CCS 库或用户历史库。
- 按仓库要求执行定向测试、生成物检查、原生验收、提交门禁，归档计划并提交推送。

## 实施与验证记录

- 历史库 v14 保留 v13 的 Codex 设置，记录 Claude Code 等级是否来自 CCS。DeepSeek Harness 按文件和请求分别保存等级。只有 Claude Code 和 DeepSeek Harness 的解析修订变化，重启命中缓存后不再重复扫描。
- 合成 v13 库验证了备份、登记中断与回滚、重试、强制重扫和来源失效。逐行核对请求、模型、分组、四项用量和费用。金标只更新 Claude Code 文件的解析修订及相应说明和校验值。
- CCS 新旧库、重复导入、先后两种导入顺序及冲突用量均有回归用例。原生等级优先，模型或四项用量冲突时不借用 CCS 等级。价格标记不会产生速度提示。
- 隔离原生窗口验证了重启后的 Claude Code 和 Codex 悬浮提示、DeepSeek Harness 来源重新启用、CCS 明细和日汇总、重复导入与修订 8、11 的重新授权。来源开关验收同步修正 Qoder 两版样例的预期，每版有两个请求，其中一个带逐请求用量。中英文视图测试覆盖悬停、移开和复制原始模型 ID。

## 依据

- [Claude 返回的实际速度](https://platform.claude.com/docs/en/build-with-claude/fast-mode)与 [Loggy 的会话读取](https://github.com/EricJiang0423/Loggy/blob/main/src/core/claude.ts#L363-L365)
- CC Switch 的 [Claude 等级](https://github.com/farion1231/cc-switch/blob/main/src-tauri/src/services/session_usage.rs#L285-L306)、[DeepSeek Harness 请求头](https://github.com/farion1231/cc-switch/blob/main/src-tauri/src/services/session_usage_dsh.rs#L600-L620)和[计价档位](https://github.com/farion1231/cc-switch/blob/main/src-tauri/src/proxy/usage/logger.rs#L104-L106)
