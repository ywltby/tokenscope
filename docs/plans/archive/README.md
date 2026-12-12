# 历史计划归档

2026-10-11 按用户要求归档全部/部分完成的旧计划，并重新核对 M1–M11。**归档表示不再独立执行，不表示全部验收通过。**

| 目录 | 数量（2026-12-13） | 含义 |
| --- | --- | --- |
| implemented | 25 | 原工程及自身验收已完成；公共发布验收仍由整合计划管理 |
| partial | 30 | 实现或自身必要验收尚有尾项；头部明确剩余任务 ID |
| superseded | 2 | 旧方案被较新要求/设计接管；必要验收已转移 |

2026-10-17 第二批归档 5 份已合入并发布的计划（UI 调整、控件材质、目录迁移、升级测试补测、发布去重），均入 implemented，头部为“2026-10-17 归档复核”；随后补入 CI 并行化（2026-10-17）与 PR2 扫描反馈（2026-10-18），同入 implemented；PR3 来源目录（2026-10-19）因发布阶段待验与遗留缺陷入 partial，剩余转整合计划 N14 / N13。

2026-10-20 第三批归档启动恢复与 SQLite 并发调查两份计划，均随 PR #16 合入并发布 v0.5.2，入 implemented。2026-10-21 补入 SQLite 打开锁等待回归修复（PR #19 / v0.5.5，N15 关闭）及[合入与发布解耦](implemented/2026-10-21-release-on-version-change.md)（PR #21 / #22 跳过发布，PR #23 / v0.5.6 正常发布，N16 关闭），同入 implemented。当时共 48 份；N14 第 1、2、3 项关闭，仅第 4 项权限拒绝 fixture 由整合计划承接。

2026-10-22 补入两份价格同步专项：[TLS 信任修复](implemented/2026-10-22-emudhra-tls-trust-fix.md)随 PR #29 / v0.5.7 发布，并在包含 PR #30 解析修复的 main `cb35f83` 上完成两价格源组合复验，归档 implemented；[OpenRouter 时间条件解析修复](partial/2026-10-22-openrouter-override-conditions.md)随 PR #30 / v0.5.8 发布，main CI、原生、Release 全成功，安装后设置页手动同步按用户决定保留待验，归档 partial 并由 N11 承接。随后补入 [Codex 压缩用量补计与线程设置模型归属](implemented/2026-10-22-codex-compaction-usage.md)（PR #35 / v0.5.10，合并 `a31540f`）与[价格同步告警汇总](implemented/2026-10-22-sync-log-aggregation.md)（PR #37 / v0.5.11，合并 `0fabf24`；汇总行措辞随 v0.5.12 修正），均归档 implemented。

2026-10-24 补入[测试临时目录清理](implemented/2026-10-23-test-temp-cleanup.md)（B1 随 PR #44 合并 `fde7762`；前置 PR #42 经用户批准合并 `4fc46c6`；B2 随 PR #46 合并 `58d0d15`，发布 v0.5.13），归档 implemented；两类历史失败根因未定位仅记录，其余夹具治理为后续候选。

2026-11-04 补入[用户协议更新后的重新同意实施计划](implemented/2026-10-28-consent-updates.md)：四个任务（共同同意修订 3、版本守卫、升级与原生验收、收口）随 PR #52 / PR #53 合并 `3d11fa5` 并发布 [v0.6.1](https://github.com/ywltby/tokenscope/releases/tag/v0.6.1)（预发布，2026-11-03，main CI/原生/Release 与安装五场景、八组单跳、两条连续链全过），归档 implemented；AC07 暂缓、N10 开放与 D5 3.4 人工签字由整合计划与收口计划承接。现共 54 份，归档不把人工待验项标为通过。

每份文件的归档复核头部优先于其“归档前原文”。原文保留当时状态/版本/命令/失败与成功记录；旧“继续 active”要求由本次用户归档要求取代。

2026-12-06 从保留分支恢复 [Go + MyGo 迁移定稿计划](partial/2026-12-03-migrate-go-mygo.md)，归入 partial。产品主干已随 PR #91 合入，但本次没有逐项重跑原计划的所有验收；原决策与多轮审查保留，后续执行以当前总账和[本轮整合计划](../active/2026-12-06-preserved-work-integration.md)为准。各批次文字保留当时统计，顶部表格按归档目录实数更新。

2026-12-13 补入[用量采集、历史纠正与原生界面修复](implemented/2026-12-12-usage-history-ui-repair.md)。12 项完成本地复验，归入 implemented。历史证据不足的处理边界与实窗覆盖环境见执行记录。

唯一当前待办：[整合计划](../active/2026-10-11-consolidated-remaining-work.md)。完整映射：[计划总账](../README.md)。25 份专项事实核对：[审计索引](../audits/README.md)。

优先级：用户明确要求 > 较新计划 > 较旧计划 > 未确认建议。不要为了满足旧表格恢复 CLI、内置价、sidechain 排除、日志删除即清零、自动 CCS 同步或旧视觉布局。
