# Windows 原生验收目录大小指纹误报审计

> 2026-12-08。关联任务：官方渠道优先计价。本记录只维护本次指纹异常的定因、修复边界与验证；原始失败证据保持失败。修复已通过定向回归及新原生验收。

## 结论

本次 `ui-pricing` 真实数据保护指纹差异已定位到 **Windows 目录大小字段的不稳定取值**。只读探针在同一棵 125 条目目录树上，用实际观察到的单个非根目录大小 `0` 替换句柄查询值 `12288`，其他元数据和文件内容摘要保持不变，精确重建原失败的完整前摘要；句柄查询与打开后的路径查询则精确重建完整后摘要。

Microsoft 的 [`WIN32_FILE_ATTRIBUTE_DATA` 文档](https://learn.microsoft.com/en-us/windows/win32/api/fileapi/ns-fileapi-win32_file_attribute_data) 对 `nFileSizeHigh` 和 `nFileSizeLow` 均明确写道：**“This member does not have a meaning for directories.”**（2026-12-08 核对。）因此 Windows 目录的该字段不能作为用户数据变化判据。修复范围限定为 Windows 目录大小归一为 `0`，保留目录路径、类型/模式、修改时间，以及普通文件大小和内容等既有检查。

## 原失败及证据来源

原运行证据位于 `qa-artifacts/official-pricing-20261207-native/`，包括套件、`ui-pricing` 主场景及其 `status-recovery` 子场景的 `evidence.json`。三个检查都报告同一个匿名条目的 `metadata` 差异，没有 `content`、`added` 或 `removed` 差异。原记录如下：

| 含义 | SHA-256 |
| --- | --- |
| 本次失败的前摘要 | `f23fd2663a698b89cb59d7ac40ac8f0e62cb6d29d724ac513af231f9c30fa7a0` |
| 本次失败的后摘要 | `797a6079b874de9a3f28c16774b79e35ed83037ca11ce45285e1e5842f01abae` |
| 历史 `native-sources` 失败的前摘要 | `191361393ac66f9a06ea042670b96d4fbe3b031500f0d90ec9a9358fabf27102` |

历史摘要来源为 `qa-artifacts/preserved-work-20261206/native-sources/evidence.json`，并已登记于[交接审计](2026-12-06-preserved-work-handoff.md)。本次定因不靠后摘要相同推断两次失败必然同源；下文用独立观察和精确重建说明目录大小字段的影响。

本次只读探针的脱敏输出和回收记录保存在 `qa-artifacts/official-pricing-20261208-metadata-probe/`：

- `result.json`：第一轮观察，UTC `2026-12-07 16:19:35.1763455` 至 `16:19:54.6493271`（北京时间 12-08 00:19）。
- `reconstruction.json`：第二轮观察及单目录大小替换重建，UTC `2026-12-07 16:21:02.7909425` 至 `16:21:22.8202803`（北京时间 12-08 00:21）。
- `diagnostic-recycle.json`：一次性真实数据只读探针、合成实验探针、临时 ZIP 和辅助归档文件均已移入 Windows 回收站，并核实五条回收记录。一次性源码不入库，也不另行归档；长期维护的修复和回归测试由 Git 跟踪。

两轮都观察 125 个条目，`unstable_file_observations` 均为 `0`。探针以 `OPEN_EXISTING` 和只读权限打开条目，拒绝重解析点及离线文件；普通文件内容只用于内存计算摘要，不保存正文、文件名、真实路径、逐文件内容摘要或原始文件时间戳。输出保留整树摘要、运行时间、匿名差异和目录大小数值。本文复核已有证据，不另行读取真实业务文件。

## 观察与精确重建

第一轮有两个目录发生纯大小差异，分别为根目录和一个非根目录：

- 打开前 `Lstat` 与目录枚举的整树摘要均为历史前摘要 `191361…`。
- 句柄查询、打开后、读取后、关闭后及遍历后的路径查询摘要均为本次后摘要 `797a…`。
- 变化只涉及目录 `size`；所比较的 `mode`、`mtime` 均不变，普通文件没有不稳定读取观察。第一轮尚未重建本次前摘要 `f23fd…`。

第二轮将本次前后摘要的差异精确限定到一个非根目录：

| 第二轮观察方式 | 该目录大小 | 完整整树摘要 |
| --- | --- | --- |
| 目录枚举 | `0` | 精确等于本次前摘要 `f23fd…` |
| 打开前 `Lstat`、句柄查询及打开后各次查询 | `12288` | 精确等于本次后摘要 `797a…` |
| 以句柄视图为基准，仅将该目录大小替换为枚举实际观察到的 `0` | `0` | 精确等于本次前摘要 `f23fd…` |

最后一行是 `single_directory_size_reconstructions` 中的实测重建结果。它只采用已观察到的值，没有搜索任意数值、改动目录模式或时间，也没有改动文件大小、内容摘要和条目集合。`reconstruction.json` 的唯一差异为该非根目录的 `lstat_vs_enumeration` 大小差异，其余字段稳定。完整 SHA-256 在原 JSON 与上表的原始摘要表中保留，缩写只用于行文。

原守卫为匿名条目使用运行时随机 HMAC 密钥，未持久化密钥。原运行的匿名条目不能从现存记录逆向恢复，也不能跨探针运行直接关联匿名标识。**定因依据是同一序列化算法的整树前后摘要精确重建，以及单字段替换的反事实对照**；它不要求恢复真实条目名称。顺序采样仍非原子文件系统快照，本结论只解释已记录的指纹差异，不把它扩大为对原运行所有 I/O 的完整追踪证明。

## 实现机制与修复边界

原 [fingerprint.go](../../../internal/e2e/fingerprint.go) 将 `info.Size()` 无差别写入所有条目的元数据与摘要。虽然已将 `DirEntry.Info()` 改为 `os.Lstat()`，本机 Go 1.27.4 的 `os/stat_windows.go` 仍优先以 `GetFileAttributesEx` 获取普通文件和目录属性；`Lstat` 本身不保证与打开句柄后的视图相同。探针直接观察到打开目录前后的大小取值变化，单独更换查询 API 不能赋予该目录字段业务含义。

本次已实现的最窄修复及保留约束为：

1. 仅在 `GOOS == windows` 且条目为目录时，把参与指纹和差异比较的大小统一为 `0`。
2. 目录仍检查路径/存在性、类型及模式、修改时间；保留新增、删除、链接目标和读取失败检测。
3. 普通文件仍比较真实大小、修改时间、模式和内容摘要；非 Windows 行为保持原有语义。
4. 守卫仍在各原生场景及套件结束时执行，首次失败的锁存规则不改；不以重试、忽略整个 `metadata` 类别或替换基线消除失败。
5. 原始验收及探针证据保持原样。修复后的原生运行使用新的证据目录，单独登记构建来源与执行结果。

现存 USN 脱敏摘要没有匹配到保护树变更，隔离 trace 的路径均在夹具内，三次原生应用均正常退出。这些是辅助事实；本次归因的决定性证据是两种合法观察视图及其完整摘要重建。最后访问时间不在原指纹字段中，也不用于解释本次差异。

## 合成实验与回归验证

独立合成大目录实验记录在 `qa-artifacts/_fingerprint-metadata-probe-20261208/size-observations.json`：共 90 个样本，其中 72 个样本的 `Lstat` 目录大小非零，而对应父目录枚举大小均为 `0`。实验覆盖不同文件数量、名称长度及目录操作，支持目录大小不适合参与 Windows 指纹的判断；这些合成样本不替代前述真实保护树的脱敏摘要重建。

该实验中的长名采样已成功，随后 Windows 回收站对超长路径回收失败，因此保留 `qa-artifacts/retained/ts-go-1857413086`（原路径 `target/_g/ts-go-1857413086`，2026-12-09 同盘归档，NTFS 身份不变）和包装器根 `tokenscope-go-hbc4n_eo`。该失败属于实验夹具回收限制，未据此判定产品功能失败，也未放宽回收规则或改用永久删除。

正式回归采用 32 个短名合成文件，避免把长名实验的回收限制带入测试：

| 阶段 | 证据与结果 |
| --- | --- |
| 修复前红灯 | `qa-artifacts/official-pricing-20261208-metadata-probe/regression-red-package.log`：`TestFingerprintIgnoresUndefinedWindowsDirectorySize` 实测合成 `profile` 目录大小 `4096`，预期指纹值 `0`；条目大小和完整摘要断言均失败。包装器报告测试退出码 `1`，E2E 包耗时 `29.626s`。 |
| 修复后绿灯 | 同目录 `regression-green.log`：`python -B scripts/run_go_tests.py ./internal/e2e` 退出码 `0`，E2E 包通过，耗时 `27.444s`；包装器根 `tokenscope-go-6_1lmorz` 的 Windows 回收站条目已核实。 |

红灯夹具 `qa-artifacts/retained/ts-go-3750990145`（原路径 `target/_g/ts-go-3750990145`，2026-12-09 同盘归档，NTFS 身份不变）和包装器根 `tokenscope-go-pxmadam8` 按失败保留。另有两次向包装器传入 `-run` 参数的调用，被包装器接口以退出码 `2` 拒绝，未执行测试；对应 `regression-red.log`、`regression-red-assertion.log` 保留为调用错误记录，**不作为红灯回归证据**。

新增负例分别修改目录 `mtime`、目录 `mode` 和普通文件大小，均验证摘要改变、守卫报错并锁存失败。既有同大小文件内容变更及 `content`、`added`、`removed` 等差异测试保留并在上述包测试中通过，未忽略整个元数据类别。

回归测试随后将“操作系统报告的目录大小必须非零”的环境前置断言改为日志记录，以兼容合法返回 `0` 的文件系统；本机红灯观察到的 `4096` 继续保留在原日志。条目大小归一、全部条目存在性、普通文件大小和完整摘要等核心断言均保留，最终测试形态由后续提交门禁验证。

## 原生验证与当前状态

修复只改变验收驱动及其测试；新的 `ui-pricing` 运行使用修复后的驱动，并复用原受控应用 EXE，SHA-256 仍为 `59f65b5c5112b6fef431b3f825be41fde855ddb49aafb178f1b0c1f1fffabbc4`。固定应用二进制，以便直接验证驱动修复的作用；不把原应用产物描述为重新构建。

原构建记录为 `qa-artifacts/official-pricing-20261207-build/build-record.json`，新运行使用独立证据目录 `qa-artifacts/official-pricing-20261208-native-fixed/`。执行退出码 `0`；`qa-artifacts/official-pricing-20261208-metadata-probe/native-fixed.log` 输出：`1 native scenarios, 6 interaction contracts, real-data fingerprint unchanged: true`。这是一项选定的原生场景及其两个子场景，未表述为全部原生场景通过。

已逐项复核套件 `evidence.json`，以及以下三个场景的 `evidence.json` 和 `cleanup.json`：

| 场景证据目录（相对新运行目录） | 场景及真实数据保护检查 | 隔离根 | 回收结果 |
| --- | --- | --- | --- |
| `ui-pricing/` | `passed`；`real_data_untouched` 为 `true` | `target/_g/e-1600532505` | `recycled` |
| `ui-pricing/status-recovery/` | `passed`；`real_data_untouched` 为 `true` | `target/_g/e-1255403952` | `recycled` |
| `ui-pricing/large-table/` | `passed`；`real_data_untouched` 为 `true` | `target/_g/e-3226294038` | `recycled` |

三个场景均无失败项、待验项或错误，四次应用启动均退出码 `0`；三份回收收据均无错误。套件状态为 `passed`，完成 6 项交互契约，`missing_contracts` 为空，`real_data_untouched` 为 `true`。

本次套件的前后摘要均为 `191361393ac66f9a06ea042670b96d4fbe3b031500f0d90ec9a9358fabf27102`。两者按修复后的目录大小归一规则重新计算，没有改写旧证据、采用旧基线或把历史失败改判通过。该值与历史某次前摘要相同，不改变两次执行采用的指纹规则和结果记录。

- 已完成：两轮只读探针、完整摘要重建、探针源码复核、Microsoft 字段语义核对、Windows 目录大小归一修复、E2E 包红绿回归，以及新原生定价场景、真实数据保护和三个隔离根回收验证。
- 首次提交门禁在输入核对阶段拒绝未暂存的本地探针 `main.go`（`fingerprint-commit-gate.log`）。一次性探针现已回收，未放宽门禁。后续尝试（`fingerprint-commit-gate-final.log`）通过普通、验收模式后在竞态阶段中断，没有生成提交。恢复后重新执行正常门禁，另存 `fingerprint-commit-gate-resumed.log`。本地结果不等同于远端 `gate` / `native-ui` 或发布安装验收。
- 原 `qa-artifacts/official-pricing-20261207-native/` 的套件与场景继续保持 `failed`，不追改为通过；上述新结果由独立运行证据支撑。
