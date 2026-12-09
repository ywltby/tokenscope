# Phase 4 黄金取证

`manifest.json` 固定 Rust 基准完整 SHA、冻结时刻、默认时区、输入文件时间戳，以及所有输入、输出和批准差异清单的 SHA-256。基准只使用合成数据。SQLite 种子放在 `input/seed/`，每次运行先校验其字节，再为独立工作区创建自己的应用历史库。旧库升级绝不回写种子。联接夹具只声明两个合成相对路径，在完成普通目录预检后于各自临时根内创建；正式验收构建仍拒绝预先存在的重解析点。

| 夹具 | 核对内容 |
| --- | --- |
| `core` | 五应用、同应用嵌套根、三来源价格、19 位长小数、分段和峰谷分档、DST 回拨、滚动窗口、四种分组和独立翻页 |
| `junction_conflict` | 真实 Windows 联接导致双方来源冲突，仍保留健康同应用根，同时完整比较冲突对象及相对路径 |
| `import_migrate` | v1→v6 保留历史行 ID、代次和亚秒时间，回填旧观察时间以及 Codex 别名 |
| `import_precision` | CCS 原始导入和旧 `f64` 精度修复，保留覆盖边界及原修订号 |
| `claude_approved/{alias,delimiter}` | 各自独立核销同事实的两条会话别名，以及分隔符导致的副本键碰撞 |
| `mixed_zone` | 同日同模型的不同来源时区分别归桶，保留 2 次请求、input 40、output 60 |

CodeBuddy CLI 在冻结 Rust 基准后加入。Go 专项 `TestCodeBuddyGoldenExport` 以 `testdata/fixtures/codebuddy/projects/demo/s1.jsonl` 的五行合成记录走完整导出，核对两个步骤各自的模型、会话、项目和身份。四个用量字段应为输入 300、输出 47、缓存写 0、缓存读 1,400。旧夹具逐项核对新增的 CodeBuddy CLI 来源状态。

## 历史双边对账与当前离线重放

1. 从 `manifest.json` 的完整 SHA 建立独立的临时 detached worktree。仅在该检出应用 `oracle/clock.patch`，再将 `oracle/export_golden_oracle.rs` 复制到该检出的 `crates/tokenscope-core/examples/`。当前 Go 工作树不包含 Rust 源码。前 3 步仅用于从历史提交重新取证，日常复验直接执行第 4 步。
2. 在独立检出运行 `cargo build --locked --offline -p tokenscope --features golden-clock --example export_golden_oracle`。时钟补丁只改变本基准编译中查询、采集登记和导入取时，不改变事件时间、计价、防伪证据、重试或生产逻辑。
3. 从 Go 工作树设置 `$env:TOKENSCOPE_GOLDEN_RUST` 为该可执行文件的绝对路径，再执行 `go test ./internal/core/integration_test -run '^TestGoldenDifferential$' -count=1 -v`。每套先检验两份字节相同的 Rust 跨根副本，再用 Go 的独立副本对账。三个引擎进程各自使用自己的游标。
4. 不安装 Rust 即可运行 `go test ./internal/core/integration_test -run '^TestGolden(Replay|EvidenceMetadata|ApprovalRegistry)' -count=1 -v`。回放将全部输入复制到所选独立临时根，不依赖原取证机器的工作目录。
5. 重新冻结时，可在步骤 3 设置 `$env:TOKENSCOPE_GOLDEN_CAPTURE = '1'`，只将通过门禁的规范化 Rust 输出收集到 `target/go-phase4-evidence/golden-capture/`。核对差异后再更新目标夹具和清单。生成器 `python -B -X utf8 testdata/golden/oracle/capture_manifest.py` 只创建新的清单；`--stdout` 可无写入预审。临时目录和独立检出均遵循仓库的 Windows 回收站规范。

## 核心回归与规模门禁

[回归索引](../../internal/core/integration_test/port_coverage.tsv) 将 `566b266` 的 88 个 Rust 核心套件逐项对应到 Go 用例。7 个原本依赖真实用户数据或实时价格服务的套件使用合成资料与回环服务验证，禁止读取真实目录或请求外部服务来补测。`TestPortCoreSuiteLedgerHasAllPinnedCasesAndNamedGoWitnesses` 检查这 88 项的固定清单、完成状态及 Go 测试引用，离线运行不需要 Rust 源码。

使用 PowerShell 在 Windows 单独运行规模门禁，避免与其他压测混跑：

```powershell
$env:CGO_ENABLED = '0'
$env:GOFLAGS = '-tags=mygo_nowebview'
$env:TOKENSCOPE_SYNTHETIC_SCALE = '1'
go test ./internal/core/integration_test -run '^TestPort(AC09SyntheticCollection|HistoryQueryScale|FilteredQueryVariantSequence)$' -count=1 -v
```

三个用例分别走 52,000 条真实解析与入库流程、100 万条键集翻页与内存记账，以及 50,000 条历史数据与 9,000 条价格的 10 组过滤查询。所有输入由测试创建。百万行测试报告冻结查询的保留字节和独立采样的 `HeapAlloc`，不把采样值当成保留记账。

## 比较边界

除计划指定的四类会话字段外，比较器保留数组顺序、JSON 类型、null 与缺失的区别，以及金额的逐字符精确值。它只替换约定的路径根组件，保留相对路径、诊断全文和认领双方。两端导出器各自按原路径和原始观察匹配数据库保存的原生键，当且仅当原键验证通过后，才为证据转储按 `<WORKSPACE_ROOT>` 重算路径相关指纹。旧镜像和副本采用各自独立的原始证据。仅在两端导出器中稳定排序 `PricingView.entries`，不更改产品排序。

`known_fixes.json` 区分逐值成对核销的批准差异与仅由 Go 专项回归验证的行为。每个逐值批准项都绑定夹具、JSON Pointer 和 Rust/Go 两侧精确值。找不到或出现额外差异都失败；没有通配、金额容差或忽略整字段。Go 专项测试也不会授权放宽任何黄金比较。
