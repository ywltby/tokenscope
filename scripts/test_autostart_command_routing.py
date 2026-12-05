"""校验隐私门后的 Go 自启接线及两个 Windows 构建的编译隔离。"""

from pathlib import Path
import json
import os
import re
import subprocess
import unittest

ROOT = Path(__file__).resolve().parents[1]
SOURCE = ROOT / "cmd/tokenscope/main.go"
RUNTIME = ROOT / "cmd/tokenscope/runtime.go"
REGISTRY = "golang.org/x/sys/windows/registry"


def routing_errors(main, runtime):
    # gofmt 顶层函数以第 0 列的右括号收尾；这里只定位接线点，不执行二进制。
    gate_start = main.find("h.gate = privacy.NewGate(")
    gate_end = main.find("\n\th.root = ", gate_start + 1)
    gate = main[gate_start:gate_end] if 0 <= gate_start < gate_end else ""
    callback = re.search(r"(?ms)^\t\tInitialize:\s*func[^\n]*\{\n(.*?)^\t\t\},", gate)
    if (callback is None or callback[1].count("initializeRuntime(") != 1
            or main.count("initializeRuntime(") != 1 or "autostart.New(" in main):
        return ["自启运行时只能在隐私闸门的 Initialize 回调中初始化"]

    body = re.search(r"(?ms)^func initializeRuntime\([^\n]*\{\n(.*?)^\}", runtime)
    if body is None:
        return ["找不到 initializeRuntime"]
    values = ("autostart.New(exe, p.cfg)", "start.Migrate()", "start.Status()", "start.Set(on)",
              "ReadAutostart: autoStatus", "SetAutostart: autoSet")
    errors = [f"隐私闸门后的自启接线缺失或重复：{value}"
              for value in values if body[1].count(value) != 1 or runtime.count(value) != 1]
    if not errors and sorted(values, key=body[1].index) != list(values):
        errors.append("创建隔离后端须先于迁移、读写及界面接线")
    return errors


def go_package(*, acceptance):
    tags = "mygo_nowebview,acceptance" if acceptance else "mygo_nowebview"
    env = {**os.environ, "GOOS": "windows", "GOARCH": "amd64", "CGO_ENABLED": "0", "GOWORK": "off",
           "GOFLAGS": f"-tags={tags}"}
    result = subprocess.run(["go", "list", "-json", "./internal/shell/autostart"],
                            cwd=ROOT, env=env, capture_output=True, encoding="utf-8", check=False)
    if result.returncode:
        raise AssertionError(f"无法核对 Windows 自启构建 {tags}：{result.stderr.strip()}")
    return json.loads(result.stdout)


def backend_errors(package, *, acceptance):
    files, imports = set(package.get("GoFiles", ())), set(package.get("Imports", ()))
    expected = {"autostart.go", "shim.go" if acceptance else "autostart_windows.go"}
    errors = [] if files == expected else [f"Windows 自启后端文件分流错误：{sorted(files)}"]
    if (REGISTRY in imports) == acceptance:
        errors.append("真实 Windows 注册表包只能由普通构建引用")
    return errors


class AutostartCommandRoutingCase(unittest.TestCase):
    def setUp(self):
        self.main = SOURCE.read_text(encoding="utf-8")
        self.runtime = RUNTIME.read_text(encoding="utf-8")

    def test_routing_uses_the_active_go_entry_not_the_retired_shell(self):
        self.assertEqual(SOURCE.relative_to(ROOT).as_posix(), "cmd/tokenscope/main.go")
        self.assertEqual(routing_errors(self.main, self.runtime), [])

    def test_real_wiring_refuses_initialization_before_the_consent_gate(self):
        main = self.main.replace("h.gate = privacy.NewGate(",
                                 "initializeRuntime(ctx, p, h.invalidate)\n\th.gate = privacy.NewGate(", 1)
        self.assertTrue(any("隐私闸门" in problem for problem in routing_errors(main, self.runtime)))
        main = self.main.replace("Initialize: func(", "BeforeConsent: func(", 1)
        self.assertTrue(any("隐私闸门" in problem for problem in routing_errors(main, self.runtime)))

    def test_real_wiring_uses_both_callbacks_and_the_configured_backend(self):
        for correct, mutated in (("autostart.New(exe, p.cfg)", "autostart.New(exe, nil)"),
                                 ("ReadAutostart: autoStatus", "ReadAutostart: nil"),
                                 ("SetAutostart: autoSet", "SetAutostart: nil")):
            with self.subTest(binding=correct):
                self.assertTrue(any(correct in p for p in
                                    routing_errors(self.main, self.runtime.replace(correct, mutated, 1))))

    def test_go_build_tags_select_only_the_correct_backend(self):
        for acceptance in (False, True):
            with self.subTest(acceptance=acceptance):
                self.assertEqual(backend_errors(go_package(acceptance=acceptance), acceptance=acceptance), [])

    def test_mixed_registry_and_shim_are_detected(self):
        simulated = {"GoFiles": ["autostart.go", "shim.go", "autostart_windows.go"],
                     "Imports": [REGISTRY]}
        self.assertEqual(len(backend_errors(simulated, acceptance=True)), 2)
        self.assertEqual(len(backend_errors({"GoFiles": ["autostart.go", "shim.go"]}, acceptance=False)), 2)


if __name__ == "__main__":
    unittest.main()
