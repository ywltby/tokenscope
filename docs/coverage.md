# 本地代码覆盖率

覆盖率只用于本地取证，**不设门禁阈值，不提交报告**。Go 和 Python 的分母与插桩方式不同，不合成为一个项目百分比。使用仓库内独立的 `qa-artifacts/coverage/` 子目录保存每次运行；如证据需要清理，按 [CLAUDE.md](../CLAUDE.md) 的回收规则处理。

## Go 语句覆盖率

普通与 acceptance 标签分开采集，均在 CGO 关闭时通过 `scripts/run_go_tests.py` 的 `run` 入口复用密闭环境、失败保留和成功核验回收站。该脚本的 CLI 只接受包路径，下面从 Python 调用同一入口，额外传入 Go 测试参数。不要用裸 `go test` 替代隔离入口；报告不包含真实窗口或安装场景，也不把独立竞态验证当成覆盖率数据。

从仓库根执行，使用未被占用的报告目录：

```powershell
$report = 'qa-artifacts/coverage/go-local'
New-Item -ItemType Directory -Path $report -ErrorAction Stop
python -B -X utf8 -c "import sys; from pathlib import Path; sys.path.insert(0, 'scripts'); from run_go_tests import run; args = sys.argv[1:]; profile = '-coverprofile=' + str(Path(args[0]).resolve()); pkg = '-coverpkg=./internal/core/...,./internal/app/...,./internal/ui/...,./internal/shell/...,./cmd/tokenscope'; sys.exit(run(cwd=Path.cwd(), race=False, acceptance=args[1] == 'acceptance', packages=(profile, pkg, '-covermode=count', '-count=1', './...')))" "$report/default.out" default
if ($LASTEXITCODE -ne 0) { throw '普通覆盖率测试失败' }
python -B -X utf8 -c "import sys; from pathlib import Path; sys.path.insert(0, 'scripts'); from run_go_tests import run; args = sys.argv[1:]; profile = '-coverprofile=' + str(Path(args[0]).resolve()); pkg = '-coverpkg=./internal/core/...,./internal/app/...,./internal/ui/...,./internal/shell/...,./cmd/tokenscope'; sys.exit(run(cwd=Path.cwd(), race=False, acceptance=args[1] == 'acceptance', packages=(profile, pkg, '-covermode=count', '-count=1', './...')))" "$report/acceptance.out" acceptance
if ($LASTEXITCODE -ne 0) { throw '验收标签覆盖率测试失败' }
go tool cover -func "$report/default.out"
go tool cover -html "$report/default.out" -o "$report/default.html"
go tool cover -func "$report/acceptance.out"
go tool cover -html "$report/acceptance.out" -o "$report/acceptance.html"
```

`-coverpkg` 固定统计核心、应用、界面、桌面壳和应用入口，`./...` 跑全 Go 包的单测。百分比是 Go 的语句覆盖率，不是分支、函数是否曾被执行、实窗交互覆盖率或全仓覆盖率。标签组合会改变实际参与编译的源文件，不直接比较两个分母。记录各自源码提交、工具版本、模式、包范围与跳过项，不转抄历史 Rust 或前端百分比。

## Python 脚本覆盖率

使用 `requirements-dev.txt` 固定的 coverage.py。通过独立的 evidence 目录区分本次数据：

```powershell
$report = 'qa-artifacts/coverage/python-local'
New-Item -ItemType Directory -Path $report -ErrorAction Stop
$env:COVERAGE_FILE = "$report/.coverage"
python -m venv .venv
.\.venv\Scripts\python.exe -B -m pip install -r requirements-dev.txt
.\.venv\Scripts\python.exe -B -m coverage run --source=scripts -m unittest discover -s scripts -p 'test_*.py'
if ($LASTEXITCODE -ne 0) { throw 'Python 覆盖率测试失败' }
.\.venv\Scripts\python.exe -B -m coverage report --show-missing --omit 'scripts/test_*.py'
.\.venv\Scripts\python.exe -B -m coverage report --show-missing --include 'scripts/test_*.py'
.\.venv\Scripts\python.exe -B -m coverage json -o "$report/coverage.json"
.\.venv\Scripts\python.exe -B -m coverage html -d "$report/html"
```

分别报告非测试脚本与测试文件；含测试文件的总数不能代表脚本覆盖。默认不采集子进程，用 subprocess 执行的脚本路径未计入时不能推断未测试。

## 历史覆盖率基线

以下数据是 2026-10-30 旧实现的本地基线。保留历史比较口径，不适用于纯 Go 版，不再执行当时命令。复核历史环境、探针与报告位置见 [v0.11.0 历史覆盖率手册](https://github.com/ywltby/tokenscope/blob/566b2664c9d74dfe6bc06589093fb8c46b76c0e5/docs/coverage.md)。

| 口径 | 历史值 |
| --- | --- |
| TS/Vue 声明全范围（含一份开发检查页） | 50 文件、912 用例，行 92.62%、语句 89.20%、函数 90.80%、分支 83.19% |
| TS/Vue 声明产品范围（剔除开发检查页） | 行 94.02%、语句 90.45%、函数 91.77%、分支 83.94% |
| Rust 普通 | 37,586 区 / 87.93%，2,400 函数 / 77.62%，24,330 行 / 89.11% |
| Rust acceptance | 38,904 区 / 87.99%，2,486 函数 / 78.00%，25,126 行 / 89.26% |
| Python 非测试脚本 / 测试文件 | 3,028 语句 / 65%，4,212 语句 / 97%；包含测试文件的合计 84% 不是脚本覆盖率 |

Rust 两种模式均未提供分支覆盖率。历史 TS/Vue 基线修补了把未执行文件记作 0/0 的统计问题；不能与修补前的覆盖率直接比较。
