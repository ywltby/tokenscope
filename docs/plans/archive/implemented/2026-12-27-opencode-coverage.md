# OpenCode 会话用量差额与模型 ID 核对

2026-12-27 · 已实施，待发布 · 基线 `ee9c90f`

## 核实结果

原[统计口径](../../../stats-semantics.md#211-opencode)只将能识别的正用量记录入账。[采集器](../../../../internal/core/source/opencode/adapter.go)原先逐会话比较计数器与已解析用量，出现差额时只传递 `Unattributed`。当时界面会提示覆盖不全，但看不到差了多少。经授权对原生库做只读核对，按记录身份、原始模型和四项用量比较，独立查询与采集器一致。逐会话差额可以对齐来源累计，现存证据不足以逐笔分配。本文不保存本机样本或统计数字。

- OpenCode V2 分别将[步骤终态](https://github.com/anomalyco/opencode/blob/v2.3.2/packages/core/src/session/projector.ts#L1089-L1105)和[辅助用量](https://github.com/anomalyco/opencode/blob/v2.3.2/packages/core/src/session/projector.ts#L1006)计入会话。辅助调用包括[标题、生成和压缩](https://github.com/anomalyco/opencode/blob/v2.3.2/packages/schema/src/session-event.ts#L160-L169)。[事件序号推进与事件留存是两个动作](https://github.com/anomalyco/opencode/blob/v2.3.2/packages/core/src/bus.ts#L400-L431)，[默认不留事件行](https://github.com/anomalyco/opencode/blob/v2.3.2/packages/core/src/bus.ts#L214)。空事件表下无法用序号差推算调用次数。
- [后台压缩已经产生计费，但摘要可能未采用](https://github.com/anomalyco/opencode/blob/v2.3.2/packages/core/src/session/compaction.ts#L416-L427)。[提交回退可删除消息](https://github.com/anomalyco/opencode/blob/v2.2.6/packages/core/src/session/projector.ts#L1131-L1162)。这些机制均能造成差额。缺少事件时不能凭缓存占比把某笔差额归为压缩或回退。
- [2.2.6](https://github.com/anomalyco/opencode/blob/v2.2.6/packages/core/src/session/compaction.ts#L905-L935) 和 [2.3.2](https://github.com/anomalyco/opencode/blob/v2.3.2/packages/core/src/session/compaction.ts#L898-L927) 的失败压缩事件保留可用消耗，省略模型。[失败消息结构](https://github.com/anomalyco/opencode/blob/v2.2.6/packages/schema/src/session-message.ts#L276-L283)也没有模型。`reason=auto` 表示自动触发，[压缩代理可以选择独立模型](https://github.com/anomalyco/opencode/blob/v2.2.6/packages/core/src/session/compaction.ts#L278-L295)。缺模型的正用量已计入，不能再补一次。

## 确认的口径

1. 保持现有请求身份、请求数、明细、模型分组和计价。只对可信 V2 会话，按应用和原生会话 ID 保存来源计数器及裁决所需的最少证据，独立于请求表。计数器本身不产生用量事件。
2. 在同一个冻结历史版本中，分项用来源累计减去该会话全部已采信的去重用量，含以前保存但源库已裁剪的记录。非缓存输入、含推理输出、缓存写入、缓存命中分别核对。全零差额不展示。计数器非法、回退、任一项为负、分支继承、来源不完整或副本互相冲突时不补差，保留原有请求并给出诊断。
3. 仅在「全部时间」且没有日期、模型、项目等细分筛选时，将已核实差额计入总用量和对应应用用量。按日、模型、项目分组只展示可归属部分。汇总数字悬停和无障碍说明列出已含差额。限定时段、明细查询和细分下钻不分摊差额，不生成额外行，不猜时间、项目、模型或费用。存在未定价用量时按现有规则说明费用不完整。
4. 模型仅用同一请求的原始字段或身份可唯一关联的证据补齐。保留已核实的模型，禁止按会话选择、前后消息、相同消耗、价格或触发原因回填。源数据确实未写 ID 时保留「未指定模型」，在悬停和无障碍说明中点明原因。后续重扫得到直接证据时原位更正，无须清库或写入 OpenCode。

## 实施与验证

- 先用合成库覆盖空事件表、失败压缩、相邻模型不同、同量异请求、混合事件和消息回退。独立事件能证明覆盖时沿用原子替换规则。缺少关联键的事件不得借用模型。对迟到事件验证差额随已知用量缩小或归零。
- 将计数器与有效性状态纳入稳定来源指纹。仅计数器变化也要刷新。升级历史库按项目规则备份和迁移。计数器、请求和扫描进度同事务更新。重启、重扫、同库异路径、停用、源文件删除、冲突、事务失败及重试均不得双计或丢失已保存事实。
- 覆盖输入含缓存、输出含推理、整数溢出、时区与跨日、应用筛选、明细分页和中英文提示。同步统计口径及设计文档。执行指定 Go 测试包装器、生成检查、隔离原生验收与提交门禁。真实数据只作授权范围内的只读对账，不随测试或提交分发。

## 实施结果

- 历史库升级到 v15。会话计数器按原生会话身份独立保存。冻结查询逐会话扣除已保存明细，只有全部时间总量和应用合计采纳可信差额。旧版或缺项数据不猜测，冲突与回退保留原请求，等后续重扫。
- 补模型时校验压缩消息身份、创建时间、终态和各项用量。缺少直接证据的历史记录继续显示「未指定模型」。总量、合计行、应用行和缺失模型均通过中英文悬停与无障碍说明提供解释。
- 合成测试覆盖 v14 升级备份、仅累计变化、已存历史抵扣、迟到事件、冻结分页、冲突恢复、非法计数、事务失败重试及大整数。原生隔离场景 `ui-source-paths` 和 `privacy-revision11-consent` 通过，核对了差额提示、请求明细、同意和重启。专项本机核对仅在内存读取与汇总，四个维度的合计均与来源累计一致，未写真实历史库。
- 本机集成测试包在竞态模式触发 Go 默认的 10 分钟超时。先并行执行三个独立的采集和筛选用例，单包复核通过。全量验收时，前序串行测试仍耗时约 536 秒，剩余时间不足。将使用独立临时目录、数据库和服务的升级与重复导入用例也改为并行调度。每次升级和导入内部的操作仍按原顺序执行。保留原有数据规模、断言、包超时和竞态检测。进程堆采样及显式开启的大规模压测维持串行。
