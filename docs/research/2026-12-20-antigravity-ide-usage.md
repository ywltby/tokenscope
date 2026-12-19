# 旧版 Google Antigravity IDE 的 token 与图片用量

**本机安装的是 Google Antigravity IDE 1.16.5，安装名为 Antigravity。** TokenScope 目前接入的是 Antigravity CLI。两者需要独立发现、解析和去重。把旧版目录加进 CLI 设置会漏掉本次全部 5 份会话。

按旧版客户端保存的非零用量统计，5 份会话中有 **1,789 个不同的响应 ID，合计 196,598,800 token**，其中缓存读占 165,560,351。这个数字包含报错时仍有记录的用量。若要求所属生成或步骤、响应尝试两层都没有错误标记，剩下 **1,736 条、191,800,681 token**。两种口径均未与服务端账单核对。

**旧版有绘图功能。** 5 份会话均声明了 `generate_image` 工具，完整步骤中找到 0 次调用、0 张可确认的生成图。唯一的 WebP 与一次已完成的浏览器录制相符。现有证据无法给出图片专属 token 或费用。

## 1. 为什么安装名没有 IDE

Google 最初把编辑器和 Agent Manager 放在同一个 Google Antigravity 应用里。[首次发布说明](https://developers.googleblog.com/build-with-google-antigravity-our-new-agentic-development-platform/)描述了这两个界面。2026 年 5 月的 [2.0 公告](https://antigravity.google/blog/introducing-google-antigravity-2/)回顾时将旧应用称为 Antigravity IDE，同时推出独立桌面应用。[当前产品页](https://antigravity.google/product/)分别列出 Antigravity App、Antigravity CLI、SDK 和 [Antigravity IDE](https://antigravity.google/product/antigravity-ide/)。

本机有三项互相吻合的版本证据。

| 证据 | 核对结果 |
| --- | --- |
| `%LOCALAPPDATA%/Programs/Antigravity/Antigravity.exe` | 产品名称 `Antigravity`，文件版本和产品版本都是 `1.16.5` |
| 安装目录下 `resources/app/product.json` | `nameShort=Antigravity`，`ideVersion=1.16.5`。构建时间为 2026-02-02 23:37 UTC，北京时间为 2 月 3 日。编辑器底座的 `version=1.107.0` 与产品版本分开记录 |
| Google [更新日志](https://antigravity.google/docs/changelog/)与 [1.16.5 发布入口](https://antigravity.google/releases/?tab=ide&version=1.16.5) | 2026-02-03 的 v1.16.5 链接归入 `tab=ide`，早于 2.0 分拆 |

用户提供的两个路径分别存放**同一款旧 IDE 的用户数据和安装文件**。TokenScope 已支持的 CLI 另用 `~/.gemini/antigravity-cli`。目录名只能帮助发现来源，不能单凭 `antigravity` 推定其他版本也使用相同格式。

## 2. 怎样读全旧会话

### 数据边界

本次于 2026-12-20 03:05:52（UTC+8）完成全量复核。只在临时用户目录操作 5 个会话副本，使用安装包自带的语言服务，指定隔离的 `--gemini_dir`，关闭遥测，将服务端地址和代理指向本机不可用端口。只向该临时进程的回环地址发起本地读取请求，未启动 IDE 界面、登录账号、调用模型或写入 TokenScope 历史库。

`~/.gemini/antigravity` 下的取证清单包含 5 个 `conversations/*.pb`、89 个 `brain/` 文件、5 个 `annotations/*.pbtxt` 和 1 个 `browser_recordings/` JSON。按相对路径排序，比较文件大小、修改时间和内容 SHA-256，前后 100 个文件一致，清单摘要前 12 位为 `8df8fd02b623`。5 份会话副本复核后仍与原件逐份相符。报告只保留脱敏统计和格式证据。

[现有 CLI 适配器](../../internal/core/source/antigravity/adapter.go)从 `brain/<会话>/.system_generated/logs/transcript.jsonl` 发现请求，会话 SQLite 仅供补模型，详见[统计口径 §2.4](../stats-semantics.md)。旧版数据中这类转写文件和会话 SQLite 都为 0。直接把 `.pb` 当成 CLI 转写或普通明文消息处理没有依据。

### 读取与交叉验证

以下文件相对安装包的 `resources/app/`。用 `extensions/antigravity/dist/extension.js` 核对消息定义，使用同一扩展的 `bin/language_server_windows_x64.exe` 读取。两者 SHA-256 前 12 位分别为 `d6aadf72cb14`、`0b29e768b607`。下文用协议的 JSON 字段名。

1. **从文件发现会话。** 用 `conversations/<cascadeId>.pb` 文件名作为候选。隔离环境的 `GetAllCascadeTrajectories` 前后均只列出 4 份，漏列的一份有 3,990 步。原因未确定。
2. **核对总数和工作区。** 逐份用 `GetCascadeTrajectory` 校验 `trajectory.cascadeId`，获取 `trajectoryId`、`numTotalSteps`、`numTotalGeneratorMetadata`。5 份 `trajectory.metadata.workspaces` 都给出唯一的 `workspaceFolderAbsoluteUri`，其中 4 份与摘要一致。项目可据此归属。多工作区或路径缺失时保留未知。
3. **从偏移 0 独立分页。** 分别请求 `GetCascadeTrajectorySteps(stepOffset)` 和 `GetCascadeTrajectoryGeneratorMetadata(generatorMetadataOffset, includeMessages=false)`，都传入同一 `cascadeId`。每页用实际返回条数推进，覆盖总数后复核尾页为空。完整轨迹响应里的首批数据不再追加。提前空页、重复页、超时或总量变化都要视作读取不完整。
4. **检查引用。** 所有生成记录的 `stepIndices[]` 均能定位到步骤。反向的 `metadata.sourceTrajectoryStepInfo` 中，会话、轨迹、步骤和生成索引与正向引用相符。按 protobuf 默认值处理索引 0。只有 1,662 条生成记录，却有 1,837 个已完成的 `PLANNER_RESPONSE` 步骤，99 条生成记录各自关联多个这样的步骤。

| 实测项目 | 结果 |
| --- | ---: |
| 逐份核对的步骤总数 | 236 + 1,024 + 433 + 3,990 + 459 = 6,142 |
| 逐份核对的生成记录总数 | 51 + 244 + 133 + 1,039 + 195 = 1,662 |
| 最长会话在完整轨迹响应中直接带回的步骤 | 312 / 3,990 |
| 该会话从偏移 0 独立读取的五页 | 385 + 1,306 + 846 + 999 + 454 = 3,990 |

即使关闭 `includeMessages`，生成记录里仍可能有系统提示和工具定义，步骤里也有正文。生产接入需单独评估本地服务的版本、授权和隔离成本。只提取用量、时间、模型、工作区与去重所需标识，不记录响应头、原始返回、提示词或媒体。

## 3. 从生成记录还原响应

### 哪些数字能相加

| 来源 | 汇总字段 | 同组尝试明细 | 非零汇总组 | 展开后不同响应 ID |
| --- | --- | --- | ---: | ---: |
| 主模型生成 | `generatorMetadata[].chatModel.usage` | 同一 `chatModel.retryInfos[].usage` | 1,618 | 1,649 |
| 上下文摘要 `CHECKPOINT` | `step.metadata.modelUsage` | 同一 `metadata.retryInfos[].usage` | 53 | 139 |
| 浏览器子代理 `BROWSER_SUBAGENT` | `step.metadata.modelUsage` | 此样本没有用量明细 | 1 | 1 |
| 合计 | | | **1,672** | **1,789** |

主模型的 1,662 条生成记录中有 44 条没有非零用量。65 个摘要步骤中有 53 个给出用量。浏览器步骤同时关联发起工具调用的生成记录，其自身的模型响应有独立 ID。对后续版本发现的其他步骤类型应先验证与主生成的关系。

**先按组核对，再选一层计入。** 实测 1,557 组有带用量的尝试，逐组比较输入、输出、缓存读写、思考和正文输出，全部等于各自明细之和。取这 1,674 条明细。其余 115 组取自身用量，其中 114 组虽有重试记录却没有可用的尝试用量。最终 1,789 条都有非空且互异的 `responseId`，合计与全部 1,672 组汇总逐桶相等。

有 68 组包含多条带用量的尝试。部分汇总沿用了其中一个响应 ID，却包含整个组的 token。把两层拼起来按 ID 去重会受读取顺序影响。另有 9 组汇总缺失响应 ID，只有下层明细能恢复身份。若将来汇总与明细不相等，标记冲突、保留已有可信观察，不能把两边相加或把差额造为一次请求。

### 四桶与错误口径

[TokenScope 用量事件](../../internal/core/model/model.go)需要非缓存输入、输出、缓存读和缓存写四个整数。本版本返回的 64 位计数为十进制字符串。缺省标量按协议解为 0，非法值和溢出应单独报错。

- **输入**取 `inputTokens`。1,509 条的 `cacheReadTokens` 大于 `inputTokens`，再次扣减会出现负数。缓存读单列。样本未出现 `cacheWriteTokens`，表中按缺省 0 汇总，未验证非零缓存写。
- **输出**取 `outputTokens`。1,789 条都满足 `outputTokens = thinkingOutputTokens + responseOutputTokens`，合计为 112,521 + 1,188,540 = 1,301,061。思考、正文和 `toolCallOutputTokens` 均不另加。

| 包含全部有用量的响应 | 响应数 | 输入 | 输出 | 缓存读 | 缓存写 | 合计 token |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| 主模型 | 1,649 | 23,911,450 | 948,511 | 163,376,992 | 0 | 188,236,953 |
| 上下文摘要 | 139 | 5,739,885 | 349,759 | 2,183,359 | 0 | 8,273,003 |
| 浏览器子代理 | 1 | 86,053 | 2,791 | 0 | 0 | 88,844 |
| **合计** | **1,789** | **29,737,388** | **1,301,061** | **165,560,351** | **0** | **196,598,800** |

错误与用量可以同时出现。下表各行是对同一批数据的不同筛选，不能相加。主生成检查 `generatorMetadata[].error`，摘要和浏览器检查步骤是否 `DONE`，尝试检查 `retryInfos[].error`。只有汇总时沿用所属组的状态。

| 统计目的 | 响应数 | 合计 token |
| --- | ---: | ---: |
| 全部有记录的用量，含报错尝试 | 1,789 | 196,598,800 |
| 仅保留所属组无错误的响应，含组内重试 | 1,769 | 194,714,386 |
| 仅保留尝试本身未标错的响应 | 1,738 | 191,908,052 |
| 所属组和尝试均未标错 | 1,736 | 191,800,681 |

建议以全部有证据的响应用量做本地对账，单列错误状态。共有 51 条尝试自身标错，其中 33 条位于最终未标错的组中。即使两层都未标错，也只说明这两处状态，不保证生成内容有效或服务端一定扣费。

### 接入 TokenScope 的边界

- **请求与时间。** 为 IDE 单设来源，用来源、提供方和稳定的响应 ID 识别同一响应，保留会话与轨迹索引作观察证据。复制会话、重新分页不增加计数。主生成可取 `chatStartMetadata.createdAt`，摘要和浏览器用步骤 `metadata.createdAt`。重试明细没有逐次时间，只能沿用组时间，跨日归属有误差。按现有规则以 UTC 入库。
- **模型与费用。** 139 条摘要响应给出 Gemini 2.5 Flash 或 Flash Lite，其余 1,650 条为 `MODEL_PLACEHOLDER_*`。只有 5 条生成记录附带 `plannerConfig.modelName`，它描述选择配置，不能据此给所有历史响应套用固定映射。模型未确认时保留原始枚举作证据，展示未知，费用未知。配额、积分和 token 分开处理。
- **采集方式。** 不扩展 CLI 的目录匹配。此次验证了相同版本语言服务能读会话副本，尚未验证无安装包的纯文件解析或其他版本的兼容性。若产品接入，需独立授权并处理快照、缺页和版本不匹配。本报告没有修改采集、历史库、计价或隐私设置。
