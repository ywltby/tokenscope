# 对照 CC Switch 的 ZCode 用量采集与 TokenScope 接入

建议把 ZCode 接成 TokenScope 的第六个原生来源，直接读取 `~/.zcode/cli/db/db.sqlite` 的 `model_usage`。同机桌面端和 CLI 使用同一库时只采一次。现有「从 CCS 导入」是用户手动补回 Claude Code 历史的独立功能，其应用过滤和历史覆盖规则都有明确约定。[TokenScope 统计口径 §5](../stats-semantics.md) · [CCS 导入的应用过滤](../../internal/core/ccsimport/request.go) · [ZCode 本地存储研究 §6](2026-10-11-zcode-session-storage.md)

本次对照 CC Switch v4.0.51 和 ZCode 源码 `82a618d4`，另以 ZCode 实际建表定义创建了内存合成库。历史覆盖数字引自仓库 2026-10-11 的脱敏研究，本次未访问用户会话库。

## CCS 从哪里取数

| 环节 | CC Switch v4.0.51 的实际行为 |
| --- | --- |
| 路径 | 取 CCS 设置里的 ZCode 根或默认 `~/.zcode`，拼接 `cli/db/db.sqlite`。ZCode 自身配置还支持 `storage.sessionDbPath`、`ZCODE_SESSION_DB_PATH` 和兼容名 `ZCODE_SESSION_DB`，后两者是数据库文件路径。 |
| 扫描 | 比较主库与 `-wal` 两者较新的修改时间。变化后以只读连接查询整张请求表，忙等待上限 5 秒。表缺失表示该库无此账本，已有表查询失败则报告错误。 |
| 请求 | 一条 `model_usage.id` 对应一条账本记录。跳过 `running`，遇到在途行仍可导入同批终态，保留游标待下轮重查。CCS 兼容空状态为 `completed`，还为错误日志保留零 token 的 `error` 行。 |
| 写入与去重 | 写到 CCS 自己的 `proxy_request_logs`，记录 `app_type=zcode`、`data_source=zcode_session`、`request_id=zcode_session:<id>` 和 FRESH 输入口径。持久去重表确保旧明细滚入日汇总后再扫描也只计一次。 |

来源见 [CCS 路径解析](https://github.com/farion1231/cc-switch/blob/v4.0.51/src-tauri/src/zcode_config.rs#L426-L449)、[扫描与游标更新](https://github.com/farion1231/cc-switch/blob/v4.0.51/src-tauri/src/services/session_usage_zcode.rs#L99-L207)、[字段与状态](https://github.com/farion1231/cc-switch/blob/v4.0.51/src-tauri/src/services/session_usage_zcode.rs#L285-L329)、[零用量筛选与入库](https://github.com/farion1231/cc-switch/blob/v4.0.51/src-tauri/src/services/session_usage_zcode.rs#L393-L535) 和 [ZCode 环境配置](https://github.com/zai-org/ZCode/blob/82a618d43999f50b22115cfba5d602ec2c6b9e8b/apps/zcode-cli/packages/adapters/src/config/env-config.adapter.ts#L14-L32)。

## 请求与四桶如何映射

| TokenScope 字段 | ZCode 原生证据与建议口径 |
| --- | --- |
| 普通输入 | `input_tokens - cache_read_input_tokens - cache_creation_input_tokens`，两种缓存都已含在原始输入中。 |
| 输出 | `output_tokens`。单列的 `reasoning_tokens` 是输出明细，不再累加。 |
| 缓存读、缓存写 | 分别取 `cache_read_input_tokens`、`cache_creation_input_tokens`。缓存写保留总量，分档未知。 |
| 总量与金额 | 四桶和等于原始 `input_tokens + output_tokens`。可拿 `computed_total_tokens` 对账。金额交给 TokenScope 现有计价器按请求估算，缺价沿用未知语义。 |
| 身份、模型、时间 | `RecordID=model_usage.id`，会话取 `session_id`，模型取本行原始 `model_id`，时间取 `started_at` 的 Unix 毫秒并按 UTC 保存。CCS 会截到秒并用当前时间兜底；建议保留原精度，无效时间计入诊断。 |
| 项目 | 可选读取 `session.id, directory`，按 `model_usage.session_id = session.id` 左连接。目录可更新，只作为此次采集的会话项目线索，不能据此填入请求发生时或会话创建时的 cwd。缺表、缺匹配或路径不可用时保留用量，项目按未知处理。 |

**请求数建议按有有效用量的终态 ID 统计。** `completed`、`error`、`cancelled` 只要有正用量都可进入；全零只记诊断。因此 CCS 有零用量错误时，两边请求数可能不同。主会话、子代理、标题、压缩等调用均使用同一规则。ZCode 把尝试序号编码进账本 ID，又按 ID 原位更新状态和 token。重扫同 ID 只占一条事实，不同 ID 即使同毫秒、同模型、同四桶也分别计数。按消息 ID、逻辑请求 ID 合并，或用 `MAX(rowid)` 增量读取，都会漏数。[ZCode 官方用量契约](https://github.com/zai-org/ZCode/blob/82a618d43999f50b22115cfba5d602ec2c6b9e8b/apps/zcode-cli/docs/design/v2/usage-observability.md#L16-L71) · [ID 的生成](https://github.com/zai-org/ZCode/blob/82a618d43999f50b22115cfba5d602ec2c6b9e8b/apps/zcode-cli/packages/core/src/runtime/methods/usage-observability.ts#L343-L349) · [原位更新](https://github.com/zai-org/ZCode/blob/82a618d43999f50b22115cfba5d602ec2c6b9e8b/apps/zcode-cli/packages/adapters/src/storage/session-store/repositories/usage.ts#L78-L108) · [会话目录更新](https://github.com/zai-org/ZCode/blob/82a618d43999f50b22115cfba5d602ec2c6b9e8b/apps/zcode-cli/packages/adapters/src/storage/session-store/repositories/sessions.ts#L29-L48)

对符合当前 schema 的记录，读取时校验整数类型、非负值、缓存之和与总量溢出。缓存之和超过输入时计入坏行，避免 CCS 的截零行为掩盖数据矛盾。上游回归样例的总输入为 1,000，含缓存读 300、写 200，输出为 100。应得到普通输入 500、输出 100、缓存读 300、缓存写 200，合计 **1,100**。[ZCode 定义](https://github.com/zai-org/ZCode/blob/82a618d43999f50b22115cfba5d602ec2c6b9e8b/apps/zcode-cli/packages/adapters/src/storage/session-store/schema.baseline.sql#L101-L141) · [CCS 缓存写回归用例](https://github.com/farion1231/cc-switch/blob/v4.0.51/src-tauri/src/services/session_usage_zcode.rs#L771-L795)

## TokenScope 的改动位置

1. **注册来源。** 在 `internal/core/source/zcode` 封装发现与解析，向发现层注册固定候选。首版可支持默认库和启动环境显式指定的绝对库路径，按文件去重，精确限定到文件名。当前发现层按目录认领，需把文件覆盖接入同应用重叠与跨应用冲突检查。CCS 根覆盖与 ZCode 的文件覆盖属于各自的配置。[来源发现](../../internal/core/source/discovery/discovery.go) · [采集分派](../../internal/core/report/collect.go)
2. **处理 SQLite 活库。** 普通来源当前以主文件大小、修改时间等判断是否跳过。ZCode 即使主库未变，WAL 中也可能已提交新请求。可复用 `FreezeReadOnly` 取得主库和 WAL 的一致副本，用同一份快照的摘要决定解析和登记。只投影请求 ID、会话、时间、模型、终态和四个计数，加上可选项目目录；无须读取错误消息、转写、原始用量 JSON 或任务索引。整库页会短暂进内存，需按合成库验证体积和峰值。Windows 快照使用 `FILE_SHARE_READ`，持写句柄时可能只能在释放后补采。遇到占用或超限要披露原因，保留已有历史和重试机会；持续运行中的可采性需单独验证。[快照实现](../../internal/core/sqliteengine/capture.go) · [Windows 共享模式](../../internal/core/sqliteengine/capture_windows.go) · [已有活跃 WAL 写者测试](../../internal/core/sqliteengine/capture_windows_test.go)
3. **写入已有历史库。** 增加 ZCode 的应用标识、批内去重和历史强别名，以账本 ID 区分逻辑记录，来源文件路径只作来源证据。若保留同一源 ID 终态修正，应按同一事实更新；对不同副本的冲突值先诊断，避免按遍历顺序覆盖。成功写入与登记指纹保持同一事务，有在途请求时保留重查入口。来源停用、删除或一次扫描失败均保留已采历史。[事件身份](../../internal/core/model/model.go) · [批内去重](../../internal/core/dedupe/dedupe.go) · [历史写入入口](../../internal/core/report/native.go)
4. **设置、隐私与验收。** 登记第六个来源总开关、来源诊断、应用筛选和中英文标签。新增数据库读取范围需更新共同同意修订，说明原始页进入内存以及实际保留的字段；同意前禁止探测。验收入口需识别新的真实来源根和文件覆盖，测试只用合成目录。查询、聚合和计价可复用已有的四桶事件接口。[设置与同意修订](../../internal/core/settings/settings.go) · [隐私披露](../privacy.md) · [来源状态](../../internal/core/report/source_status.go) · [桌面筛选](../../internal/ui/views/dashboard.go) · [验收隔离](../../internal/core/acceptance/preflight.go)

## 历史覆盖与验证

**建议首版明确覆盖有请求账本的历史。** 仓库旧版样本中有两个早期会话只有 `message` 用量，合计约 9,600 万原始输入 token；另一方向也有标题、压缩等合法账本行缺少 `assistant_message_id`。旧消息回补值得单独设计：先证明旧会话或记录确实无账本覆盖，再只提取结构化用量字段，并验证将来出现账本时仍只计一次。消息与账本不能直接相加，也不能要求每条账本行都关联一条消息。[既有脱敏样本 §5.2–5.4](2026-10-11-zcode-session-storage.md)

本次内存实验使用 SQLite 3.50.4 和上游的 `session`、`model_usage` 建表定义。先放入一条已完成请求（1,100 token）、一条同毫秒同用量的在途尝试、一条有用量错误（43 token）、一条零用量错误、一条零用量取消。建议口径得到 **2 条 / 1,143 token**，按 CCS 的零用量错误规则得到 **3 条 / 1,143 token**。原 ID 的在途尝试更新为完成后，建议口径连续两次查询均为 **3 条 / 2,243 token**。实验验证了字段投影、终态过滤与算术；历史库幂等、活库并发和界面接线仍需实现后的集成测试。

落地时另外用合成 fixture 覆盖仅 WAL 变化、写句柄持有与释放、同库副本、不同请求同毫秒、旧库缺表与 schema 损坏、缓存越界、跨统计时区午夜、未知项目及来源停用后历史保留。现有计划仍把 ZCode 列为候选，本次结论供实施排期使用。[项目整合计划](../plans/active/2026-10-11-consolidated-remaining-work.md)
