# Qoder 与 Qoder CN 的本地 token 用量核验

2026-12-25 · Windows · 研究记录

**本次两版明文转录都能识别请求，但没有可入账的逐请求 token 数。** 输入、输出、缓存写、缓存读同时为零时，样本里仍有正数的上下文占用比例和 Credits。把这些记录作为零用量导入会增加请求数，还会误报费用。暂不接入汇总、请求明细或定价。

## 1. 重新核对了哪些数据

[10 月的 Qoder CN 专项研究](2026-10-11-qoder-cn-session-storage.md)第 3、6 节记录了转录结构和旧版主会话的对照结果。首次核对仅涉及两版的本地明文数据。只投影记录类型、版本、请求身份、时间、窗口与用量相关字段，跳过正文和工具内容。检查文件清单、大小和修改时间是否稳定。首次核对没有启动客户端、访问凭据或读取加密账本。下表的版本来自转录行的 `version`，与安装器登记的应用版本分开核对。

| 版本与记录类型 | 明文 token 四项 | 本文件的 `runtime-config.contextWindow` |
| --- | --- | --- |
| Qoder `1.1.96-hotfix.8` 主会话 | 全零 | 只有 `null` |
| Qoder CN `1.1.75-hotfix.1`、`1.1.79-hotfix.7` 主会话 | 全零 | 只有 `null` |
| Qoder CN `1.1.64` 主会话 | 全零 | 有可用窗口值，与旧报告的主会话输入合计一致 |
| Qoder CN `1.1.64` 子代理 | 全零 | 没有窗口配置记录 |

旧报告中 935 次主会话请求的 `context_usage_ratio × contextWindow` 合计为 235,502,566 个输入 token，本次能复现。这个数含缓存命中，无法从比例中拆出缓存或输出。旧报告中的 231 次子代理请求也没有自己的窗口证据。新版转录中，主会话也可能缺少窗口。不能套用固定窗口、把主会话窗口套给子代理，或按比例分摊费用。

## 2. 本地读取时要区分的三种布局

- **明文会话。** 国际版和国内版的根分别是 `~/.qoder/projects/` 和 `~/.qoder-cn/projects/`。本次命中 `<项目>/<会话>.jsonl`，子代理单列于 `<项目>/<会话>/subagents/*.jsonl`。筛选带 `message.usage` 的 `assistant` 行，按应用（国际版或国内版）、`sessionId`、`requestTokenAnchor.requestId` 核对唯一性，用 `message.id` 交叉检查。一次请求可能有多条消息块，时间戳和行数都不能充当请求标识。新旧写入版本可出现在同一份文件中。
- **IDE 转录。** [Qoder Hooks 文档](https://docs.qoder.com/extensions/hooks)另举了 `<项目>/transcript/<会话>.jsonl` 这种布局。本次未命中。发现该布局后还需验证字段及其与主转录的重复关系。
- **旧版 SQLite。** [TokenTracker 调研第 5.3.5 节](2026-10-14-tokentracker-usage-statistics.md)提及 Windows 应用数据目录下的 `SharedClientCache/cache/db/local.db`。本次常见位置未命中。若取得旧版样本，先用[受保护快照](../../internal/core/sqliteengine/paged_snapshot.go)核对 `chat_message.token_info`，再检查 `chat_record`、`chat_session` 关联是否放大行数。同一请求可能被补写或在两种存储中重复出现。在身份和重叠范围明确前，不叠加两个来源。

## 3. 会话状态文件复核

[Qoder 会话管理](https://docs.qoder.com/zh/cli/sessions)和 [Qoder CN 会话管理](https://docs.qoder.cn/cli/sessions)都说明，主转录旁的同名会话目录中有 `state.json`，用途为保存会话状态。两份文档均未承诺其中包含 token 账本，也没有规定用量的统计范围。

后续只读检查了该文件的存在性、更新时间和外层 JSON 结构。两版有请求的主会话均有对应的非空文件，外层字段及类型与 10 月已验证过的 CN 样本一致。没有发现可直接读取的明文 token 计数，也有未观察到请求的会话存在同类文件。

**可以确认两版沿用了会话状态文件。** 外层结构与旧版一致，支持沿用加密存储的推断，不能证明内部仍包含相同的计数。此次未解密或读取受保护的内容。新版是否保存四项真实用量、能否区分模型以及是否包含子代理，仍需官方接口或导出结果独立核对。

## 4. 下一步怎样验证

1. **优先验证有明确来源的用量。** [Qoder CN SDK](https://docs.qoder.cn/cli/sdk/cost-usage)提到 `result.usage` 包含 token 用量。[国际版 SDK](https://docs.qoder.com/cli/sdk/references-python)也定义了 token 字段。需要以独立的合成会话验证运行时是否返回非零数值，以及作用范围是单请求、单轮还是会话累计。SDK 运行结果不能证明历史转录保留了同样的信息。
2. **核对统计口径。** 分别对照单次请求、多次工具调用、缓存命中、子代理和恢复会话。先确认 `input_tokens` 是否包含缓存读写，再映射到[四个互斥桶](../stats-semantics.md)。若只有累计量，应单独评估汇总支持，不能虚构请求时间、模型或费用。
3. **排除伪精度。** [国际版用量面板](https://docs.qoder.com/cli/usage)和[团队用量 API](https://docs.qoder.com/zh/account/teams/openapi/usage)提供 Credits 相关信息。Credits 与 token 没有固定换算率，`billable` 只说明是否计入额度。不能将额度差额当输入量，也不能靠这个标志筛掉真实的非计费请求。

当前证据只适用于已核对的转录和路径。没有运行 SDK、发送模型请求或验证旧版数据库。后续若取得明确的逐请求计数，应先用合成数据覆盖全零占位、字段缺失、重放、跨来源重叠和缓存重复计算。
