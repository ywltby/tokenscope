# 在装有旧版 Antigravity IDE 的电脑上验证读取方式

适用于 Windows 旧版 1.16.5。参考[实施计划](../plans/active/2026-12-20-antigravity-ide-usage.md)和[原始研究记录](2026-12-20-antigravity-ide-usage.md)。在 `feat/antigravity-ide-usage` 分支的仓库根目录执行。下列开发命令不会启动 IDE 或语言服务，也不会访问 TokenScope 的正式历史库。只在使用者授权的电脑上检查真实会话。不要把会话、日志、轨迹、截图或响应明细传回开发机。

## 1. 先运行合成对照

需要仓库规定的 Go 工具链及已缓存的依赖。在读取真实文件前完成工具链准备。检查期间保持离线。

```powershell
$env:CGO_ENABLED = '0'
$env:GOFLAGS = '-tags=mygo_nowebview'
$env:GOPROXY = 'off'
$env:GOTOOLCHAIN = 'local'
python -B scripts/run_go_tests.py ./internal/core/source/antigravityide ./cmd/antigravity-ide-probe
if ($LASTEXITCODE -ne 0) { throw '合成测试失败' }
$line = Get-Content -Raw -Encoding UTF8 testdata/fixtures/antigravity-ide/retries.json | ConvertFrom-Json | ConvertTo-Json -Depth 12 -Compress
$line | go run ./cmd/antigravity-ide-probe -verify
if ($LASTEXITCODE -ne 0) { throw '合成投影核对失败' }
@($line, $line) | go run ./cmd/antigravity-ide-probe -compare
if ($LASTEXITCODE -ne 0) { throw '合成对照失败' }
```

两次均应得到 4 个响应、125 token。此处重复输入只验证命令本身，不能证明真实读取正确。PowerShell 的 JSON 转换只用于这份小型虚构样例。

## 2. 只读检查旧版安装和会话外层

```powershell
$app = Join-Path $env:LOCALAPPDATA 'Programs\Antigravity\resources\app'
$dir = Join-Path $env:USERPROFILE '.gemini\antigravity\conversations'
go run ./cmd/antigravity-ide-probe -inspect -app $app -conversations $dir
```

若安装在其他目录，仅把 `$app` 改为该安装的 `resources\app` 绝对路径。不要扫描磁盘、进入其他版本目录或改用正在运行的 IDE。命令先核对 `product.json` 的 `ideVersion`，再计算两份安装文件的 SHA-256。只有版本为 1.16.5 且两文件均可读才会检查会话。安装摘要前缀与旧报告相符只代表定位证据，不授予执行权限。只有已授权的独立会话副本、没有安装目录时可省略 `-app`，此时仍无法证明版本。

检查只枚举指定目录下直接存在的 `.pb` 文件，逐个校验路径、身份、长度、修改时间和前后内容摘要。会话单文件上限 256 MiB，安装文件上限 512 MiB，目录最多 10,000 项，目录检查限时 3 分钟。安全检查失败、文件变化或超限则停止，不返回部分总数。

| 输出字段 | 解释 |
| --- | --- |
| `Installation` | 版本、扩展和服务程序的完整 SHA-256，以及是否符合历史摘要前缀 |
| `Files / Skipped / Empty` | 读到的会话文件数、跳过的异常文件名或类型数、空文件数 |
| `Wire / IDMatches` | 外层可完整解析为 protobuf 的个数，以及其中顶层字段值与会话文件名标识完全一致的个数 |
| `Gzip / Zstd / Opaque` | 有相应压缩标记或外层结构未识别的个数。未识别不能推断原因 |
| `Layout` | `no-files` 表示没有读到文件，`unverified` 表示还没有经过逐响应对账的磁盘解码器 |

## 3. 形成真实对照

1. 只核对经过授权的文件和安装组件。根据已验证的结构定义编写最小读取器，不能用服务消息结构推定磁盘布局。无法识别时记录缺少哪一层证据，不猜字段、不搜索对话内容，不尝试绕过保护。
2. 若需同版语言服务，先用合成输入验证计划中的进程身份、系统级外联阻断、文件隔离、端点归属、取消与回收。未通过即停止。不得借用运行中的服务、只靠代理隔离、把原目录交给进程或关闭防护。可在验证通过后仅用一次性隔离副本核对。关闭进程并检查回收和原件未变。
3. 将每个会话投影到 `internal/core/source/antigravityide` 的 `Header`、`Step`、`Generator` 和 `Usage`。仅保留样例规定的字段，时间为 RFC 3339，计数为十进制字符串。使用生成记录和步骤各自的绝对索引，保留从 0 开始的合法引用。真实分页要通过 `Pages` 接口逐页验证，不能用内嵌首批记录冒充完整会话。
4. 对照程序只在内存中生成精简的单行 UTF-8 JSON，通过匿名管道直接送入 `-verify`，不要落盘或回显。每行是一份完整会话。使用 `-compare` 时每两行依次给出同一会话的独立读取和同版本对照，逐个核对响应标识、生成组、时间、已知模型、四桶和错误状态。命令只返回统计或固定错误类别。缺页、总分冲突、缺 ID、总数相符但明细不同时不能通过。独立核对项目归属和文件清单，不能仅凭输出总量判通过。
5. 仅在文件集合确实没变时参考历史结果，5 个会话、6,142 步、1,662 条生成记录、1,672 个非零组、1,789 个唯一响应、196,598,800 token。若样本已变化，使用同一批文件的两种独立结果对照。禁止把参考数字写进解析器。

**返回内容。** 仅返回检查命令的匿名摘要、合成是否通过、逐响应对照是否已做、各类差异数量及仍需核实的格式。不要返回用户路径、会话或响应标识、原始字节、正文、模型输入输出、工具详情、临时副本或服务日志。验证有代码改动时按仓库约定测试后提交至同一开发分支，禁止提交真实数据，不合并、不发版。
