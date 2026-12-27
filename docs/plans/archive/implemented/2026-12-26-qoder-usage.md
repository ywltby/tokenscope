# Qoder 与 Qoder CN 用量接入

2026-12-26 · 已实现（按用户确认的四项口径，依据提交 `4fc2be7` 的解密核心实施并完成主链合入）

## 1. 目标与现状核对

提交 `4fc2be7`（`internal/core/source/qoder`）已实现 Qoder 与 Qoder CN 本地会话账本的只读解密读取：

- 从已安装的 Qoder / Qoder CN 客户端目录（Windows 注册表卸载项及标准安装路径下的 `.qoder-versions/<ver>/resources/` 或 `resources/`）定位 `qoder-worker-runtime*.mjs`，在进程内动态提取 AES-256-GCM 主密钥（不将密钥硬编码进 TokenScope）。
- 扫描 `~/.qoder/projects/<project>/<session>/state.json` 与 `~/.qoder-cn/projects/<project>/<session>/state.json`，结合 `workspaceDirectories` 或同级 `<session>.jsonl` 中的 `cwd` / `directories` 构造 AAD `{sessionId, projectHash, segmentKey}` 解密用量段 `Ledger`（含 `UpdatedAt`、`Latest`、`LatestRequestID`、`Total`、`Credits`）。
- 通过 `TokenUsage.NormalizedBuckets()` 将 OpenAI 语义的 `input_tokens` 扣减 `cache_read_input_tokens`（下限 0），得到互斥四桶。

当前尚未接入项目主链路（`model`、`discovery`、`dedupe`、`history`、`report`、`settings`、`privacy`、`acceptance`、`ui`、`locales`、`resources/icons`、`e2e` 与构建/升级清单），且 `internal/core/source/qoder` 尚无测试与验收隔离门禁。

## 2. 数据范围与边界

- **应用标识与默认目录**：新增 `qoder`（显示名 `Qoder`，默认目录 `~/.qoder/projects`）与 `qoder-cn`（显示名 `Qoder CN`，默认目录 `~/.qoder-cn/projects`）。
- **读取边界**：仅以只读方式读取 `<projectsRoot>/*/*/state.json`、为推导 `projectHash` 所需读取同级 `<session>.jsonl` 的 `cwd`/`directories` 元字段，以及定位本地安装目录中的 `qoder-worker-runtime*.mjs` 用于主密钥恢复。不启动第三方客户端，不联网，不保存会话正文、工具输出、`credits` 金额或任何凭据/密钥。
- **验收与测试隔离**：新增 `acceptance` 构建与 `AcceptanceRoot` 隔离护栏；将 `.qoder`、`.qoder-cn` 纳入 `acceptance/preflight.go`、`scripts/run_go_tests.py`、`scripts/prepare-native-acceptance.ps1` 的受保护路径。隔离或注入场景禁止探测宿主 Windows 注册表或真实安装目录，只使用传入/合成的密钥源与合成夹具。
- **隐私与共同同意**：因新增对 `~/.qoder/projects`、`~/.qoder-cn/projects` 及客户端安装运行时的只读访问，将共同同意修订号由 `11` 升至 `12`，同步更新 [隐私政策](../../../privacy.md) 与 [用户许可协议](../../../terms.md)。

## 3. 统计与去重不变量

1. **会话级主链记账**：`state.json` 的 `Usage.Total` 是主链会话级累计四桶总量（不含子代理；新版明文转写 token 全零且 `contextWindow` 为 `null`，无法可靠拆分为逐请求四桶）。每个非零有效会话产出 1 条会话级 `UsageEvent`，不虚构逐请求拆分；`Usage.Total` 四桶全零的会话跳过并计入 `skipped_zero_usage`，不增加请求数。
2. **四桶与算术校验**：沿用 `NormalizedBuckets()` 归一（`Input = max(0, input_tokens - cache_read_input_tokens)`，`Output = output_tokens`，`CacheWrite = cache_creation_input_tokens`，`CacheRead = cache_read_input_tokens`）并通过 `ValidateBuckets()` 校验 `uint64` 上界，禁止回绕或饱和。
3. **身份与多根去重**：强身份方案为 `qoder-session`（按应用命名空间隔离 `qoder` 与 `qoder-cn`，身份值编码 `(SessionID, SegmentKey)`）。同一应用多目录副本或重复扫描不重复计费；不同应用间同 `SessionID` 互不覆盖。
4. **会话增长与故障保护**：同一会话随后续对话增长时（`UpdatedAt` 更晚，或同刻 `Revision` / 总量更高），允许原位更新该会话事实并推进代次，不触发纠错备份；同刻或较早快照若发生不可调和冲突则保留已采信事实并输出诊断。解密失败（缺少主密钥、AAD/GCM 认证失败、结构无效、缺少有效时间戳或用量段歧义）的会话登记为结构化故障提示（不静默按 0 写入、不缓存成功指纹、保留已有历史）。
5. **项目与模型口径**：使用通过 AAD 校验的 `ProjectRoot`，经 `projectpath.Normalize` 映射为规范项目根（跨工具同目录合并）；缺失时归为 `(未知)`。不将 `credits` 当费用或 token，不将内部别名 `qfmodel` 用于计价；缺失或无法确认唯一模型时标记 `ModelMissing`（显示「未指定模型」，不计价）。
6. **启停与历史保留**：停用来源后隐藏其图标与统计并停止探测/读取，保留历史库已保存数据；重新启用后立即恢复显示。

## 4. 已确认的四项产品口径

已向用户确认并锁定以下四项口径（经授权只读核对本机脱敏样本 `Qoder 0.6.8` / `Qoder CN 0.5.18` 后确定）：

1. **默认开关策略**：同意隐私与用户许可修订 `12` 后，`qoder` 与 `qoder-cn` 均**默认开启**（`Enabled: true`，同 Claude/Codex/WorkBuddy/MiMo/ZCode）；同步递增 `SettingsFormatRevision` `8 → 9`、`PrivacyPolicyRevision` `11 → 12`，并补全 `scripts/fixtures/settings_migrations.json` 的 `1->9 .. 9->9` 迁移矩阵。
2. **模型归属策略**：经本机脱敏样本核对，实采 `credits.byModel` 与同级 `.jsonl` 均仅记录内部路由/档位别名（`dfmodel`、`gfmodel`、`qfmodel`、`hmodel`、`qmodel_latest`、`qmodel_latest_preview`、`auto` 等），且跨别名共用同一累计账本 `Total`。因此将 Qoder 内部/多别名/缺失模型会话统一标记为 `Model = model.UnknownModel` 且 `ModelMissing = true`（界面显示「未指定模型 / Unspecified model」，保持不计价、不猜测也不把 `qfmodel` 当价格键）。仅当 `credits.byModel` 未来出现唯一、非占位且非上述内部路由/档位别名的真实模型 ID 时才保留该模型名。
3. **会话事件时间戳**：采用 `Usage.UpdatedAt`（为空时依次回退 `state.json` 顶层 `UpdatedAt` → `CreatedAt`），使续聊活跃会话能进入「今日 / 近 24 小时」统计。
4. **应用图标方案**：从本机已安装客户端静态资源 `resources\app-icon.ico` 提取 256×256 PNG（不启动第三方客户端），双版区分图标：`resources/icons/qoder.png`（白底黑环 `Q` 徽标）与 `resources/icons/qoder-cn.png`（右上角折角 `CN` 徽标）。

## 5. 实施步骤

确认上述口径后按以下阶段实施：

1. **完善 `internal/core/source/qoder` 与合成测试（先红后绿）**
   - 补齐 `Discovery`（受控扫描 `*/*/state.json`，防重解析点/硬链接循环，支持 `AcceptanceRoot`）及隔离测试作用域（避免测试与验收触摸宿主注册表和真实安装目录）。
   - 补充 `Parse`/读取适配器，输出统一的 `UsageEvent`（含会话项目根归一、时间戳解析、全零跳过、模型标记与结构化故障收集）。
   - 为 `qoder` 编写三件套测试与合成夹具（合成 `qoder-worker-runtime.mjs` + AES-256-GCM 加密 `state.json` + 伴随 `.jsonl`）：覆盖路径发现与缺目录、正常解密与桶归一、两版隔离、主密钥缺失/认证篡改降级、全零与溢出容错、cwd 回退与重复扫描。
2. **接入核心链路（`model` / `discovery` / `dedupe` / `history` / `report` / `settings` / `privacy` / `acceptance`）**
   - `internal/core/model`：新增 `Qoder`（`"qoder"`）与 `QoderCN`（`"qoder-cn"`）及 `NativeIdentity`（`qoder-session`）和 `IsUnknownModel` / `ModelMissing` 支持。
   - `internal/core/source/discovery` & `internal/core/acceptance`：注册两版默认根（`~/.qoder/projects`、`~/.qoder-cn/projects`）和验收根（`sources/qoder/projects`、`sources/qoder-cn/projects`），完善 `acceptance/preflight.go` 及测试/验收脚本中的保护目录列表。
   - `internal/core/dedupe` & `internal/core/history` & `internal/core/report`：接入去重与历史入库（支持同一会话随 `UpdatedAt`/`Revision` 增长原位更新及失败不登记指纹）、指纹缓存与结构化诊断（`FaultQoder...`）。
   - `internal/core/settings`、`internal/app/privacy`、`scripts/fixtures/settings_migrations.json`：按确认后的默认开关策略更新设置定义与迁移测试（若默认开启则 `SettingsFormatRevision` 8→9 并补全 `1->9..9->9`），`PrivacyPolicyRevision` 11→12，更新 `docs/privacy.md`、`docs/terms.md` 及 `privacy` 嵌入文档测试。
3. **接入界面、图标、双语与文档**
   - `resources/icons/` & `scripts/build-inputs.json`：嵌入 Qoder 与 Qoder CN 图标并更新构建清单。
   - `internal/ui/views/` & `locales/`：在汇总筛选栏与「设置 → 数据源」接入两应用（最小窗宽 980px 不折行、不溢出），补齐中英文名称与诊断文案，运行 `go tool mygo generate` 与 `go tool mygo i18n check`。
   - 同步更新 `docs/stats-semantics.md`、`DESIGN.md`、`README.md`、`CLAUDE.md` 与 `internal/e2e`（含隐私重签与 Qoder/Qoder CN 合成端到端/视觉场景）。
4. **全量验证与归档**
   - 按 `CLAUDE.md` 串行运行：`go vet`（双模式）、`go tool sqlc diff`、`go tool mygo i18n check`、`python -B scripts/build_inputs.py --check`、`python -B scripts/run_go_tests.py`（普通 / `--acceptance` / `--race` / `--race --acceptance`）、以及受控 `cmd/native-acceptance` 场景。
   - 全部通过后归档计划、更新 `docs/plans/README.md`，按仓库提交规范分批提交并推送 `research/qoder-usage`。

## 6. 实施与验收结果

- 已完成 `v0.18.0` 升级起点登记，并将版本按 `minor` 递增至 `0.19.0`。
- 静态检查、构建输入校验、`scripts` 单测（486 项）、以及 Go 全量测试四种模式（普通、`acceptance`、`race`、`race + acceptance`）在本轮代码最终定稿前均通过，仅随后补充修复了 `internal/e2e/scenarios_ui_sources.go` 的通知滚动查找并在定稿后复跑对应门禁。
- 受控原生 UI 验收中，全部 15 个隐私场景（含 `privacy-revision11-consent` 修订 11→12 升级迁移）、`ui-source-paths`（含 Qoder / Qoder CN 生效目录与通知滚动恢复）、`ui-collection-status`、`ui-identity`、`ui-pricing`、`ui-refresh`、`ui-antigravity-ide`、`ui-system` 等均通过；`ui-single-instance` 因当前 Windows 会话无前台窗口（`ForegroundHWND=0`）而在 `first_window_foreground` 失败（`first_window_restored_visible` 通过），需在解锁交互桌面或 CI `native-ui` 环境完成单实例前台聚焦与 `ui-visual` 复核。
