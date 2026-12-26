# Codex 请求速度档位、思考等级与历史补全

2026-12-26 · 已确认，实施中 · 基线 `7371ea3`

## 目标与不变量

在请求明细中悬停 Codex 的原始模型 ID，查看该次请求记录的速度档位和思考等级。支持现存会话自动重扫，保留历史库中已经确认的所有用量。

- 这两个字段只描述请求时的本地设置。它们不证明服务端实际使用了相应的速度，也不触发价格倍率。
- 请求身份、配对与去重规则、原始模型 ID、时间、项目、请求数、Token 四桶、估算费用和聚合分组保持原样。不因补全元数据多记一次请求。
- 只读现有 Codex 来源。不读取当前配置来推测历史，不依赖 CC Switch 数据库或代理，不保存对话、提示词或完整设置。缺字段、字段损坏或来源已删除时不猜值，不丢弃合法用量。

## 实施顺序

1. **采集与配对**　先用合成 JSONL 固定预期。扩展 `internal/core/source/codex` 的字段白名单，按行序跟踪 `turn_context` 和 `event_msg/thread_settings_applied`。速度读取 `service_tier`，映射 `priority` 和 `fast` 为 Fast，`ultrafast` 为 Ultrafast，明确标准档为 Standard。完整线程快照清除速度时回到标准档。局部轮次缺速度时继承同会话已知设置，无证据保持未知。思考等级优先读取本轮 `effort`，兼容 `reasoning_effort` 与 `reasoning.effort`。新轮次缺失时清空上一轮等级，保留明确的 `none`。只接受短的有效档位标识。新会话清空两项。
2. **逐请求归属**　在 `token_usage_record` 或独立 `token_count` 形成请求时保存当时的设置。匹配的记录与计数之间发生切档，仍用原请求的设置。覆盖强响应、仅计数、弱配对、额度通知、远程压缩、续聊和副本。跨文件无可靠继承证据时保持未知。
3. **历史库与重扫**　历史库从 v12 迁移至 v13，增加两个可缺省的请求字段，保留升级前备份和原有数据。更新 SQL、sqlc 生成物、原生写入、查询及持久格式校验。仅更新 `codex.ParseRevision`，让下一次正常采集重读已启用且仍可访问的旧文件。按既有身份和来源证据原位补全，避免副本冲突覆盖已知值。元数据变化须刷新查询快照。再次采集无变化时命中缓存。来源缺失或暂时停用时保留历史，恢复后再补。
4. **界面**　两个字段随请求明细返回。在原模型文字上复用 MyGo 悬浮提示和无障碍说明，提供中英双语。示例为「速度档位　Fast」「思考等级　xhigh」。只有一项有记录时仅展示该项，均未知时不增加提示。不增列、徽标或常驻说明。原有选择复制、筛选、排序、分页以及其他应用保持不变。
5. **交付**　同步统计口径、界面规范和必要的格式登记，按仓库规则验证、归档、提交和推送。

## 验收

- 解析测试覆盖同一会话多次切换、清除档位、旧格式、非法字段和跨会话重置，确保不会串到相邻请求。
- 从旧库和未变动的旧文件走正常采集入口，比较补全前后的事件身份、行数、请求数、Token 四桶、费用和分组。验证重复重扫、重启、来源删除和扫描中断的结果。
- 中英文交互测试核对悬停、移开、复制、无障碍说明及缺值表现。隔离原生界面验收使用合成数据，覆盖重启后的历史展示。
- 运行定向测试、sqlc 与本地化检查及仓库提交门禁。用户已单独授权只读核对本机 Codex 日志的字段覆盖率，只报告脱敏统计。

## 参考依据

[Codex 线程设置快照](https://github.com/openai/codex/blob/2c3aa99b28a441c46d5ccff3deb0e794d7cef93b/codex-rs/protocol/src/protocol.rs#L2605-L2636)和[轮次上下文](https://github.com/openai/codex/blob/2c3aa99b28a441c46d5ccff3deb0e794d7cef93b/codex-rs/protocol/src/protocol.rs#L3836-L3876)定义来源字段。参考 CC Switch 的[会话解析](https://github.com/farion1231/cc-switch/blob/e8049ce95e3f1914b379d4e35cbae56c08d0f77a/src-tauri/src/services/session_usage_codex.rs#L1624-L1735)与[切档测试](https://github.com/farion1231/cc-switch/blob/e8049ce95e3f1914b379d4e35cbae56c08d0f77a/src-tauri/src/services/session_usage_codex/tests.rs#L2753-L2820)。
