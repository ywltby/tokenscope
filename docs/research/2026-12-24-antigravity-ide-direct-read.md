# 旧版 Antigravity IDE 1.16.5 会话 `.pb` 的纯 Go 直读

**2026-12-24。** Windows 1.16.5 的 `conversations/<cascadeId>.pb` 是加密会话，没有可供识别写入版本的文件头。当前实现先核对本机安装，通过后才读取授权目录下的会话，并独立验证每份文件。测试和窗口验收使用合成数据，不依赖本机安装。

## 文件格式与字段依据

对 1.16.5 构建、会话样本和解密后的轨迹结构核对出以下字段：

- 密文使用 GCM，无 AAD；文件前 12 字节为 nonce，其余为密文和认证标签。
- `gemini_coder.Trajectory` 是完整的会话根消息。文件名为 `cascadeId`；轨迹头包含 `trajectory_id`、`steps`、`generator_metadata`、`cascade_id` 和 `metadata`。
- 只投影用量、时间、模型标识、工作区、响应标识、分组和重试信息；提示词、正文、工具定义和媒体不保留、不落库、不输出。

| 消息 | 字段 |
| --- | --- |
| `gemini_coder.Trajectory` | 1 `trajectory_id`；2 重复 `steps`；3 重复 `generator_metadata`；6 `cascade_id`；7 `metadata` |
| `gemini_coder.Step` | 1 `type` 枚举；4 `status` 枚举；5 `metadata` |
| `exa.cortex_pb.CortexStepMetadata` | 1 `created_at`；9 `model_usage`；20 `source_trajectory_step_info`；28 重复 `retry_infos` |
| `exa.cortex_pb.CortexStepGeneratorMetadata` | 1 `chat_model`；2 重复 `step_indices`；5 `error` |
| `exa.cortex_pb.ChatModelMetadata` | 4 `usage`；9 `chat_start_metadata`；17 重复 `retry_infos` |
| `exa.cortex_pb.ChatStartMetadata` | 4 `created_at` |
| `exa.cortex_pb.SourceTrajectoryStepInfo` | 1 `trajectory_id`；2 `step_index`；3 `metadata_index`；4 `cascade_id` |
| `exa.codeium_common_pb.ModelUsageStats` | 1 `model` 枚举；2 `input_tokens`；3 `output_tokens`；4 `cache_write_tokens`；5 `cache_read_tokens`；6 `api_provider`；9 `thinking_output_tokens`；10 `response_output_tokens`；11 `response_id` |
| `exa.cortex_pb.RetryInfo` | 2 `usage`；3 `error` |
| `exa.cortex_pb.CortexTrajectoryMetadata` | 1 重复 `workspaces`，每个 workspace 的字段 1 是 `workspace_folder_absolute_uri` |

`CortexStepType` 中用到的是 `USER_INPUT=14`、`PLANNER_RESPONSE=15`、`ERROR_MESSAGE=17`、`CHECKPOINT=23`、`CODE_ACKNOWLEDGEMENT=83`、`BROWSER_SUBAGENT=85`、`EPHEMERAL_MESSAGE=90`、`CONVERSATION_HISTORY=98`、`KNOWLEDGE_ARTIFACTS=99`、`CODE_ACTION=5`；`CortexStepStatus` 的 `DONE=3`。提示词、工具定义、消息正文和媒体不投影，也不写入历史库或输出。

## 1.16.5 模型识别

保留明确枚举 `312 → gemini-2.5-flash`、`330 → gemini-2.5-flash-lite`。`ide-pb-v2` 增加下列四组映射，要求同一条用量同时提供模型和供应商。安装包枚举中 24 表示 Google Gemini，26 表示 Anthropic Vertex。

| 模型枚举 | 供应商 | 模型 ID | 本机核实依据 |
| --- | --- | --- | --- |
| 1008（M8） | 24 | `gemini-3-pro-high` | 3 份生成配置与 4 个生成组的重试错误均给出此名 |
| 1012（M12） | 26 | `claude-opus-4-5-thinking` | 39 个生成组的 57 条重试错误给出此名，同组有用量的响应均为 M12 |
| 1018（M18） | 24 | `gemini-3-flash` | IDE 本地模型目录将 1018 标为 Gemini 3 Flash，浏览器子代理用量也记录 1018 |
| 1026（M26） | 26 | `claude-opus-4-6-thinking` | 2 份生成配置与 1 条重试错误给出此名 |

以上证据只用于核实映射。产品不从配置、错误文字或外部目录补名。浏览器子代理的父生成模型为 M8，自身用量为 M18，须按自身用量判断。候选响应没有匹配的枚举与供应商时保留未知，其他版本需另行核实。

## 纯 Go 读取器

- [direct.go](../../internal/core/source/antigravityide/direct.go)：`DirectPages` 解密单份 `.pb` 并实现现有 `Pages` 接口；`Read` 复用原有引用、重试和去重校验。`InspectDirect` 只汇总目录下兼容会话的计数和 token，不返回标识、路径或正文。
- [direct_test.go](../../internal/core/source/antigravityide/direct_test.go)：合成轨迹覆盖常规响应、重试展开、组汇总、步骤与生成双向引用、模型映射、工作区、错误密文、错误身份、取消、行数上限和未知来源类型。测试数据全部合成。
- [antigravity-ide-probe](../../cmd/antigravity-ide-probe/main.go) 的 `-inspect` 和 `-direct`：显式、只读的开发验证模式。它没有默认根，不启动外部进程，不联网。只应使用经授权的路径。

读取器执行边界：原始文件上限 256 MiB、步/生成记录上限 100,000、尝试总数上限 200,000；拒绝截断、认证标签校验失败、未知线型、错误字段类型、非法时间或来源引用；超过上限返回固定类别，不返回部分结果。解密后的明文只在内存中解析，解析结束后清零；归约结果只含用量、时间、模型、项目归属和身份。

## 2026-12-24 本机验证

在取得专项授权后，对安装目录 1.16.5 和 `~/.gemini/antigravity/conversations` 的 5 份会话执行：

```powershell
$env:CGO_ENABLED = '0'
$env:GOFLAGS = '-tags=mygo_nowebview'
go run ./cmd/antigravity-ide-probe -direct `
  -conversations "$env:USERPROFILE\.gemini\antigravity\conversations"
```

输出只含聚合值和计数，不含会话标识、路径或正文。5 份会话的文件合计 31,395,655 字节；结果为：

```json
{"Files":5,"Empty":0,"Skipped":0,"Sessions":5,"Steps":6142,"Generators":1662,"Groups":1672,"Responses":1789,"Main":1649,"Checkpoint":139,"Browser":1,"FailedAttempts":51,"Tokens":"196598800","Input":"29737388","Output":"1301061","CacheRead":"165560351","CacheWrite":"0"}
```

输入 29,737,388、输出 1,301,061、缓存读 165,560,351、缓存写 0。以上数字属于一次经授权的 1.16.5 样本，不是解析常量，也不要求变化后的本机数据相等。

2026-12-24 16:34（UTC+8）对同一批输入（清单摘要 `0d0a44113637`）独立解析并用隔离库核对。首次采集与 v1 重扫升级均得到 1,789 条有型号的响应，其中 M8、M12、M18、M26 分别为 644、707、1、298 条。原有 1,650 条未知记录补齐后，事件 ID、来源键、会话和项目归属保持不变。再次采集与强制刷新后，响应、分组关联、四桶及 10 天的逐日统计均一致。

## 安装校验后的实机复验

据用户提供的脱敏复验结果，原设备在提交 `6a77a02` 上使用隔离测试库复验。Windows 注册表和产品元数据均确认安装版本为 1.16.5。来源默认关闭，取消授权未采集，确认后立即采入全部 5 份会话，缺失型号的响应为 0 条。

| 指标 | 原基准 | 实机复验 | 差值 |
| --- | ---: | ---: | ---: |
| 会话数 | 5 | 5 | 0 |
| 唯一响应数 | 1,789 | 1,789 | 0 |
| 总 token 数 | 196,598,800 | 196,598,800 | 0 |

输入、输出、缓存读和缓存写均与上面的基准一致。1,672 个分组中有 68 个包含多个有效响应。按唯一响应计数，共比按组计数多 117 条。

- 两次普通刷新和两次强制刷新后，唯一响应数和总 token 数均保持不变。
- 关闭来源、重启服务并再次刷新后，历史完整保留，来源探测次数为 0。
- IDE 专项窗口验收在默认渲染下通过。两项通用隐私窗口测试遇到 NVIDIA 缓存占用，切换到软件渲染后通过。此次未确认这两项在默认渲染下通过。
- 正式数据目录指纹未变。隔离测试库已移至回收站并核实，未输出对话正文。

## 产品接入与限制

- 纯 Go 直读已作为 `antigravity-ide` 产品来源接入：默认关闭、单独授权，开启后在应用进程内直接解密并解析，不启动外部进程。来源注册、写入、分组与响应证据、去重、查询界面、法律正文和合成测试见[实施计划](../plans/archive/implemented/2026-12-20-antigravity-ide-usage.md)。
- 实机结论限于这台 Windows 设备上的 1.16.5 安装和这批经授权的会话。其他版本的兼容性未经验证。
- 读取器不把目录中不兼容的文件当作有效会话；来源关闭、文件消失或升级到不兼容格式不会删除已保存的用量事实。
