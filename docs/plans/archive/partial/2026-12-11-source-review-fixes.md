# ZCode 与 CodeBuddy CLI 审查反例修复计划

**2026-12-11 归档复核。** 下列九个定向反例已在 `e54390c` 修复并通过本地验证。对该提交的复核又发现两种 SQLite 现场、旧库换根裁决、两页诊断通知和空会话对账仍需修复，后续实施与验收统一由[数据读取复核修复方案](../../active/2026-12-11-source-read-repair.md)跟踪。

## 归档前原文

**状态**　以 `dev/zcode-codebuddy` 的 `7cd23a3` 为审查基线。本轮在隔离合成夹具上先复现每个缺陷，再验证修复。两项接入仍为同一个 `0.13.0` 开发批次，不推送、不发起 PR，不运行真实用户数据对账。

## 不变量

- 采集只读。接受 ZCode 的上一个可信提交，不跨过无效 WAL 帧、不回放未提交页、不忽略真实读取失败。PERSIST 仅在受保护句柄确认 SQLite 已清零头部时视为冷日志，热日志、持写占用、路径与链接保护不放宽。
- CodeBuddy CLI 保持限定遍历深度，projects 根和项目目录即使同路径也各按其角色扫描。文件物理归属判断继续去重，并拒绝无权跟随的链接。未完成尾段不能作为事件或稳定成功指纹，已完成前缀仍可入账。
- CodeBuddy CLI 相同步骤按事件时间、四桶总量、稳定来源键裁决。冷扫、分轮或重启必须一致，请求 ID、原始事件键、来源证据和既有查询快照不变。已保存旧事实没有足够赢家证据时不凭空改写。
- ZCode 同库可更正，不同库争议保留已采信事实。复用指纹还需确认对账所依赖的历史版本未变。汇总只显示最新可比较采集结果的运行诊断，设置发现诊断不被旧结果覆盖。同一目录的运行诊断集合未变时，不推进诊断版本。
- 普通 JSONL 按大小和修改时间复用的既有语义不在本轮改动范围。没有真实数据或原生安装证据的项目不登记为已通过。

## 工作与验收

| 项目 | 入口 | 合成回归 |
| --- | --- | --- |
| ZCode WAL 后缀 | `internal/core/sqliteengine/paged_snapshot.go` | 大事务回滚后小提交，读取到原生 SQLite 的可信提交结果，不读取未提交页。 |
| ZCode 冷回滚日志 | `internal/core/sqliteengine/capture_windows.go` | SQLite PERSIST 正常关闭且保留清零的非空文件时可读，有效热日志仍拒绝。 |
| CodeBuddy CLI 嵌套目录 | `internal/core/source/codebuddy/discover.go` | 父子 projects 同开时不漏子根，两种遍历遇到同一文件不双计。 |
| CodeBuddy CLI 裁决 | `internal/core/history/event.go`、`internal/core/history/event_correction.go` | 三个同毫秒、同总量、分桶不同的观察，冷扫与分轮及重启的四桶和费用相同。 |
| CodeBuddy CLI 未完末行 | `internal/core/source/codebuddy/parse.go`、`internal/core/report/collect.go` | 原查询跳过未换行尾段，补换行后同一服务的下一普通查询补录且不双计。 |
| ZCode 副本诊断 | `internal/core/report/zcode_collection.go` | 副本与原库一度一致，原库更正后普通读取旧副本仍保留原库结果并报告冲突。 |
| ZCode 诊断顺序 | `internal/core/report/report.go`、`internal/ui/views/notices.go` | 即使来源状态先返回，查询补采成功后旧占用不再显示，其他发现故障保留。 |
| CodeBuddy CLI 环境诊断 | `internal/core/report/source_status.go`、`internal/ui/views/notices.go` | 相对覆盖路径被忽略的原因传到设置和汇总，默认目录仍可发现，隔离模式不使用宿主覆盖值。 |
| 对账白名单 | `scripts/inspect_history.py` | `--verify-manifest` 接受合成 ZCode 事实和四桶，继续拒绝未知应用。 |

每项先跑定向测试观测预期红灯，再跑同一入口验绿。整批核对统计口径、生成资源和构建输入后，运行仓库的提交门禁（普通、验收及两种竞态模式）。远端门禁、实际安装升级与真实数据对账另行记录。

## 本地定向证据

- 两份合成 ZCode 账本的原生 SQLite 查询和适配器结果一致。有效提交后的旧 WAL 尾帧场景为 3 次、2,244 token，正常关闭的 PERSIST 场景（完整清零头部及 13 字节截短头部）均为 2 次、1,143 token。源文件清单、修改时间和 SHA-256 不变。
- CodeBuddy CLI 的重叠夹具按 3 个物理文件各读一次，共 6 次请求。相同步骤的冷扫和六种分轮重启顺序均为普通输入 7、输出 3，按合成单价估算为 0.000013 USD。未完成末行、相对覆盖路径、旧 ZCode 副本和过期占用均有独立回归。
- 对账脚本接受合成 ZCode 清单并继续拒绝未知应用。SQLC 生成物、双语目录与构建输入清单已核对。历史库结构、设置格式、共同同意修订和 `0.13.0` 候选版本不递增。
