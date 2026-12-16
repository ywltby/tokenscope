# CodeBuddy 用量接入研究

**建议先接 CodeBuddy CLI 原生会话。** CLI 的用量记录能还原单次模型调用的时间、四桶 token 和请求身份，有模型标识时还可逐请求计价。CodeBuddy IDE、VS Code 插件和 JetBrains 插件共用另一种存储，只给出已完成用户轮次的合计。支持这组客户端需要单独定义轮次、模型归属和费用展示。[CCS CLI 采集器][cli-entry] · [CCS IDE 存储说明][ide-format]

本文核对 2026-12-08 发布的 cc-switch v4.0.51（`53d25c9`），并用 TokenScope 的 Go 采集与查询入口回放了两组合成数据。CCS 对照值取自其公开测试断言。本次未访问真实 CodeBuddy 会话、账户或 cc-switch 数据库。[上游版本](https://github.com/farion1231/cc-switch/releases/tag/v4.0.51)

## 1. CLI 怎样还原一次调用

| 项目 | cc-switch 的行为 |
| --- | --- |
| 目录 | 配置根按 CCS 自定义目录、`CODEBUDDY_CONFIG_DIR`、`~/.codebuddy` 顺序取值。读取 `projects/<项目>/<会话>.jsonl`，并从已发现主文件定位 `<项目>/<会话>/subagents/*.jsonl`。子文件名无须以 `agent-` 开头。 |
| 有效记录 | 接受 `type=message, role=assistant` 或 `type=function_call`。纯工具步骤的用量可以落在第一个工具调用上。需要整数毫秒 `timestamp`，且至少一桶大于 0。推理行、工具结果和用户消息不另计。 |
| 请求身份 | 首选 **行内** `(sessionId, providerData.messageId, providerData.stepSeq)`，后两项不齐时回退 `(sessionId, 行.id)`。子代理用自己的行内会话 ID 去重，CCS 写入明细的 `session_id` 用父会话。 |
| 模型与项目 | CCS 优先取字符串 `providerData.requestModelId`，其次 `model`，去除可识别的 `custom-*:` 包装，缺模型记 `unknown`。原生行另有 `cwd`，可用于 TokenScope 归属项目。 |
| 重扫 | CCS 按文件修改时间、大小和上次完整行的字节偏移增量读取，尾部未换行留待下次。数据库按来源和请求 ID 留永久收据，重复观察及旧明细裁剪后的重读不会再增加请求数。 |

CCS 只有在文件缩短到小于已读偏移时才从头读；同大小改写已读前缀可能漏掉新内容。TokenScope 可以沿用自己的文件重解析与历史别名机制，用合成样例验证改写和复制后的结果。[配置根][cli-root] · [主会话枚举][cli-files] · [行内 cwd 示例][cli-cwd] · [子代理发现与游标][cli-children] · [请求身份][cli-entry] · [完整行和事务收据][cli-write]

### 四桶口径

| `providerData` 提供的对象 | 非缓存输入 | 输出 | 缓存读 | 缓存写 |
| --- | --- | --- | --- | --- |
| `rawUsage` | `prompt_tokens − 缓存读 − 缓存写` | `completion_tokens` | `prompt_cache_hit_tokens`、`cache_read_input_tokens`、`cached_tokens`、`prompt_tokens_details.cached_tokens` 取最大 | `prompt_cache_write_tokens`、`cache_creation_input_tokens` 取最大 |
| 只有标准化的 `usage` 对象 | `inputTokens − 缓存读` | `outputTokens` | `inputTokensDetails[].cached_tokens` 求和 | CCS 记 0 |

`rawUsage` 是对象时优先使用，两个容器只选一处。多个缓存别名可能描述同一批 token。输出已经包含推理 token。上游将缺失或不能解释的 token 数按 0 处理、扣减饱和到 0、入库单桶封顶到 `u32`。TokenScope 可沿用现有校验，区分可选字段缺省与格式错误，对负数、溢出、缓存读写合计超过 prompt 的行记录 `bad_lines`。[CCS 四桶归一与模型选择][cli-tokens] · [TokenScope 四桶校验](../../internal/core/model/model.go)

上游用同一个会话 `s1` 和消息 `m1` 构造了两步，两次请求合计 **1,747 token**。[上游合成测试][cli-test]

| 步骤 | 记录 | 非缓存输入 | 输出 | 缓存读 | 缓存写 |
| --- | --- | ---: | ---: | ---: | ---: |
| 1 | 工具调用，`rawUsage`，prompt 1200 | 200 | 40 | 1000 | 0 |
| 2 | 助手消息，只有 `usage`，input 500 | 100 | 7 | 400 | 0 |
| **两次请求合计** | | **300** | **47** | **1400** | **0** |

**实测现有 WorkBuddy 链路。** 用 `go run ./cmd/diff-harness` 在隔离目录中回放重建的上游 5 行样例（3 条无用量记录和上述 2 步），发现、解析、SQLite 入库和查询共得到 **1 次请求、1,240 token、0 坏行**。缺的 507 token 正好是只有 `usage` 的第二步。再将两步都写成能解析的 `rawUsage`，保留相同的会话、消息和不同的步骤号，解析产生 2 条事件，历史库和查询仅保留后一步。这个变体单独验证了步骤身份碰撞。[本地回放入口](../../cmd/diff-harness/main.go) · [上游样例][cli-test]

现有 WorkBuddy 解码只取 `rawUsage`，模型优先取 `model`，非缓存输入只扣缓存读，去重键使用应用、会话和 `messageId`。因此 CodeBuddy 需要独立的解码和身份规则；含缓存写的请求还需按上表扣除写入量，否则普通输入和写桶会重复计量。[WorkBuddy 解码](../../internal/core/source/workbuddy/decode.go) · [WorkBuddy 解析](../../internal/core/source/workbuddy/workbuddy.go) · [内存去重](../../internal/core/dedupe/dedupe.go)

## 2. IDE 与插件能统计到什么粒度

Windows 上，CCS 从用户主目录拼出 `AppData/Local/CodeBuddyExtension/Data`，按 `<账户>/<IDE>/<作用域>/history/<工作区>/<会话>/index.json` 定位会话。插件会整体改写索引。CCS 读 `requests[]`，要求 `state == "complete"`、有 `id`、有整数毫秒 `startedAt` 且至少一桶大于 0，以 `codebuddy-ide:<request.id>` 去重。时间归在轮次的开始时刻。写到一半、无法解析的索引留到下一轮重读。[IDE 目录与发现][ide-discover] · [请求筛选和收据][ide-entry]

四桶分别取 `inputTokens − cacheTokens − cachedWriteTokens`、`outputTokens`、`cacheTokens`、`cachedWriteTokens`。例如上游用例的输入 1000、输出 50、缓存读 600、写 100，对应普通输入 300。一次完成轮次可包含多次模型调用，`credit` 的单位是 CodeBuddy 积分。[IDE 四桶与模型][ide-fields] · [IDE 合成用例][ide-test]

CCS 从请求引用的消息里倒序最多打开 3 个 JSON，取 `extra.modelId`，再回退到工作区索引中该会话的 `selectedModelId` 或旧格式 `modelMap[请求类型]`，最后为 `unknown`。这些字段能给出一个模型线索，无法把跨模型轮次的用量拆到各次调用。TokenScope 如接 IDE，宜展示“完成轮次”和轮次总 token，将模型回退依据和可估价范围显式呈现；消息文件也应限制在会话的 `messages/` 下，仅提取所需元数据。[IDE 模型读取][ide-fields]

## 3. TokenScope 的接入位置

| 落点 | CLI 首期建议 |
| --- | --- |
| 发现 | 增加独立应用 **CodeBuddy CLI**，将默认 `~/.codebuddy/projects` 和启动时有效的绝对 `CODEBUDDY_CONFIG_DIR/projects` 作为固定候选，沿用现有根合并和跨应用冲突规则。目录遍历限定于已知主会话和子代理布局，用户只安装 CodeBuddy 也可采集。[来源解析](../../internal/core/source/discovery/discovery.go) |
| 解析 | 新增 `internal/core/source/codebuddy` 并接入发现与解析分派。复用只读打开、UTC 毫秒转换和项目路径归一。用行内可信 `cwd` 推进项目根，保留当前 cwd；只有编码目录名时使用明确的兜底身份。仅提取用量和身份元数据。[采集分派](../../internal/core/report/collect.go) · [项目路径](../../internal/core/source/projectpath/normalize.go) |
| 历史与计价 | 内存去重和历史别名使用相同的步骤身份；强键与行 ID 回退用不同的键格式，均与路径无关。保留调用自己的会话身份，跨文件复制和重扫命中同一事实；缺乏可识别会话时单独诊断，避免用公共 `unknown` 合并不同请求。保留原始模型，明确哪些包装可用于匹配价格；缺模型的有效用量保留、费用为未知。现有 `IsUnknownModel` 只对 Antigravity 生效，实现时须扩展。[事件与原生身份](../../internal/core/model/model.go) · [历史写入](../../internal/core/report/native.go) |
| 设置与同意 | 注册应用开关、状态、汇总筛选与验收隔离根。更新隐私读取范围和共同同意修订，重新同意后才启动发现。CLI 仅读取会话 JSONL，解析时跳过对话正文和工具输出，历史库只保存精简用量和身份元数据。凭据、`models.json` 和 IDE 消息文件都在 CLI 读取范围之外。[来源设置](../../internal/core/settings/settings.go) · [应用列表](../../internal/ui/views/dashboard.go) · [隐私政策](../privacy.md) · [验收路径](../../internal/core/acceptance/preflight.go) |

**CCS 数据库适合作为对照基准。** 上游两套采集器都写入 `proxy_request_logs`，均为 `app_type=codebuddy`、`provider_id=_codebuddy_session`、`input_token_semantics=2`（已扣缓存），落库时间为 Unix 秒。明细可用 `data_source=codebuddy_session` 对照 CLI，用 `codebuddy_ide_session` 对照 IDE。按相同文件范围比 CLI 请求数和四桶，避免再次从数据库的 `input_tokens` 扣缓存。旧数据压成日汇总后，分组键不含 `data_source`，相同模型等维度的 CLI 调用和 IDE 轮次可能已合并，无法可靠拆分。[CLI 写入][cli-write] · [IDE 写入][ide-entry] · [CCS 日汇总 SQL][rollup]

TokenScope 已定稿的 CCS 手动导入只用于补充 Claude Code 被清理的历史。导入映射会跳过 CodeBuddy 请求并拒绝其日汇总，查询也过滤非 Claude 的纯 CCS 历史。直接读取原生会话即可支持 CodeBuddy；若以后单独需要 CCS 历史补录，再确定跨来源身份、代理重复及混合日汇总的处理方式。[统计语义 §5](../stats-semantics.md) · [导入映射](../../internal/core/ccsimport/request.go) · [预览与汇总](../../internal/core/ccsimport/ccs.go) · [历史查询](../../internal/core/history/sql/queries.sql)

## 4. 实施时的验收样例

- 重放上面两步，并将同一步复制到另一文件：预期始终 2 次请求、普通输入 300、输出 47、缓存读 1400、缓存写 0。另设两个原始用量步骤使用相同 `messageId` 和相同四桶，核对二者均保留。
- 以 prompt 1000、缓存读 600、写 100、输出 50（其中推理 20）验证四桶为 300、50、600、100。让两个读缓存别名都写 600，再同时提供 `rawUsage` 和 `usage`，核对总量只有 1050。覆盖只有标准化用量、无模型、全零、负数及扣减下溢。
- 主会话和子代理故意复用消息 ID 与步骤号，依靠原会话区分。覆盖回退行 ID、尾行半写后补全、文件截短重写、源删除后历史留存、默认与环境目录重叠。同一组 fixture 走发现、持久化、再次采集、按应用与项目查询。
- IDE 单独用 `running → complete`、索引写到一半后完成以及跨模型轮次验证。能确定的是一个完成轮次及其 token；单个模型调用数与逐模型四桶仍取决于来源能否提供更细证据。

[cli-root]: https://github.com/farion1231/cc-switch/blob/53d25c999f6e29ff34cac52ab5c2668c04a813dc/src-tauri/src/codebuddy_config.rs#L27-L40
[cli-files]: https://github.com/farion1231/cc-switch/blob/53d25c999f6e29ff34cac52ab5c2668c04a813dc/src-tauri/src/session_manager/providers/codebuddy.rs#L30-L64
[cli-cwd]: https://github.com/farion1231/cc-switch/blob/53d25c999f6e29ff34cac52ab5c2668c04a813dc/src-tauri/src/session_manager/providers/codebuddy.rs#L339-L346
[cli-children]: https://github.com/farion1231/cc-switch/blob/53d25c999f6e29ff34cac52ab5c2668c04a813dc/src-tauri/src/services/session_usage_codebuddy.rs#L127-L195
[cli-tokens]: https://github.com/farion1231/cc-switch/blob/53d25c999f6e29ff34cac52ab5c2668c04a813dc/src-tauri/src/services/session_usage_codebuddy.rs#L44-L114
[cli-entry]: https://github.com/farion1231/cc-switch/blob/53d25c999f6e29ff34cac52ab5c2668c04a813dc/src-tauri/src/services/session_usage_codebuddy.rs#L209-L255
[cli-write]: https://github.com/farion1231/cc-switch/blob/53d25c999f6e29ff34cac52ab5c2668c04a813dc/src-tauri/src/services/session_usage_codebuddy.rs#L277-L337
[cli-test]: https://github.com/farion1231/cc-switch/blob/53d25c999f6e29ff34cac52ab5c2668c04a813dc/src-tauri/src/services/session_usage_codebuddy.rs#L363-L456
[ide-format]: https://github.com/farion1231/cc-switch/blob/53d25c999f6e29ff34cac52ab5c2668c04a813dc/src-tauri/src/services/session_usage_codebuddy_ide.rs#L1-L23
[ide-discover]: https://github.com/farion1231/cc-switch/blob/53d25c999f6e29ff34cac52ab5c2668c04a813dc/src-tauri/src/services/session_usage_codebuddy_ide.rs#L45-L133
[ide-fields]: https://github.com/farion1231/cc-switch/blob/53d25c999f6e29ff34cac52ab5c2668c04a813dc/src-tauri/src/services/session_usage_codebuddy_ide.rs#L136-L197
[ide-entry]: https://github.com/farion1231/cc-switch/blob/53d25c999f6e29ff34cac52ab5c2668c04a813dc/src-tauri/src/services/session_usage_codebuddy_ide.rs#L209-L321
[ide-test]: https://github.com/farion1231/cc-switch/blob/53d25c999f6e29ff34cac52ab5c2668c04a813dc/src-tauri/src/services/session_usage_codebuddy_ide.rs#L409-L455
[rollup]: https://github.com/farion1231/cc-switch/blob/53d25c999f6e29ff34cac52ab5c2668c04a813dc/src-tauri/src/database/dao/usage_rollup.rs#L125-L170
