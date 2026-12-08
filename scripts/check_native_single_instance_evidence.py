#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""AC10 单实例 evidence 的放行判定（只做部分验证判定，不宣布 AC10 通过）。

用途：`ui-single-instance` 场景在 GitHub-hosted Runner 上运行时，托盘区域可能
整体不可观测（Explorer 环境差异）。场景本身对不可观测项记 pending 且整体
`verification_complete=false`；本脚本把「可接受的已知未验证项」与「真失败」
分开，供 CI 步骤决定是否放行：

  - `failed` 必须为空，且每一项都必须在 `checks` 里以 `ok=false` 出现；
  - `pending` 仅限已知托盘检查，在 `checks` 中不能已经有肯定或否定结论；
  - `checks` 里 `ok=false` 的项必须全部出现在 `failed`（明细与汇总一致）；
  - 托盘六项必须**明确出现在 `checks` 或 `pending` 之一**（缺项即阻断，
    防止"六项都不存在"被当成"没有失败"）；
  - 关键项必须出现在 `checks` 且 `ok=true`；
  - 新 evidence 引用的同目录清理记录必须匹配夹具路径、身份与场景结果。

放行只表示"未验证项在允许集合内"，**不表示 AC10 通过**：输出固定
`ac10_conclusion=none`、`verdict=partial`，并列出未验证项。

退出码：0 = 放行（部分验证）；1 = 阻断。
"""

from __future__ import annotations

import argparse
import json
import stat
import sys
from pathlib import Path

# 托盘相关检查一律允许 pending：探测范围有限，pending 表示"未验证"而不是失败，
# 也绝不等同于通过。二者分属两层：
#   - Explorer 展示层：工具栏文本计数（只能说明展示，不能归属）；
#   - 归属层：按 PID 探测 (hwnd, uID)（只能说明"探测范围内找到 N 个"，
#     不能证明唯一性，也不能证明进程没注册过图标）。
TRAY_CHECKS = frozenset(
    {
        "single_tray_icon_before_second",
        "single_tray_icon_after_second",
        "tray_count_unchanged_after_second",
        "tray_owner_single_icon_before_second",
        "tray_owner_single_icon_after_second",
        "tray_owner_unchanged_after_second",
    }
)

# 归属层三项：用于计算"托盘唯一性是否取得阳性观察"，不设为必过项。
TRAY_OWNER_CHECKS = frozenset(
    {
        "tray_owner_single_icon_before_second",
        "tray_owner_single_icon_after_second",
        "tray_owner_unchanged_after_second",
    }
)

REQUIRED_OK = (
    "acceptance_root_isolated",
    "acceptance_build_identity_assumed",
    "second_process_same_isolated_root",
    "secondary_pid_differs_from_primary",
    "second_process_exit_confirmed",
    "second_process_exited_within_budget",
    "second_process_exit_code_zero",
    "first_window_restored_visible",
    "first_window_foreground",
    "first_instance_alive_after_second",
    "real_data_untouched",
)

# 必须留下明确记录的项：托盘六项（见 checks 或 pending）+ 全部关键项（见 checks）
REQUIRED_PRESENT = TRAY_CHECKS | frozenset(REQUIRED_OK)


class _EvidenceFromFile(dict):
    """来源路径属于加载上下文，不能由 JSON 中的“已验证”字段替代。"""

    def __init__(self, value: dict, source_path: Path) -> None:
        super().__init__(value)
        self.source_path = source_path


def load_evidence(path: Path) -> dict:
    source_path = path.resolve(strict=True)
    value = json.loads(source_path.read_text(encoding="utf-8"))
    if not isinstance(value, dict):
        raise ValueError("evidence 必须是 JSON 对象")
    return _EvidenceFromFile(value, source_path)


def _cleanup_reasons(evidence: dict, require_cleanup: bool) -> list[str]:
    # Live callers never downgrade to the historical format.
    if "cleanup_record" not in evidence:
        if require_cleanup or any(key in evidence for key in ("fixture", "fixture_identity", "status_scope", "retained_fixture")):
            return ["新证据缺少清理记录引用"]
        return []
    if not isinstance(evidence, _EvidenceFromFile):
        return ["清理记录缺少 evidence 文件来源，请先使用 load_evidence 加载"]
    if evidence["cleanup_record"] != "cleanup.json":
        return ["清理记录必须引用 evidence 同目录的 cleanup.json"]

    fixture = evidence.get("fixture")
    if not isinstance(fixture, str) or not Path(fixture).is_absolute():
        return ["清理证据缺少有效的绝对 fixture 路径"]
    identity = evidence.get("fixture_identity")
    if not (
        isinstance(identity, list)
        and len(identity) == 3
        and all(isinstance(part, str) and part.isascii() and part.isdecimal() for part in identity)
    ):
        return ["清理证据的 fixture_identity 必须是三个十进制字符串"]

    try:
        directory = evidence.source_path.parent
        record_path = directory / "cleanup.json"
        if record_path.resolve(strict=True) != record_path:
            return ["清理记录必须是 evidence 同目录的原始文件"]
        info = record_path.lstat()
        if (not stat.S_ISREG(info.st_mode) or info.st_nlink != 1
                or getattr(info, "st_file_attributes", 0) & stat.FILE_ATTRIBUTE_REPARSE_POINT):
            return ["清理记录必须是无链接的普通文件"]
        cleanup = json.loads(record_path.read_text(encoding="utf-8"))
    except (OSError, ValueError, RuntimeError) as error:
        return [f"清理记录读取失败：{error}"]
    if not isinstance(cleanup, dict):
        return ["清理记录必须是 JSON 对象"]

    reasons: list[str] = []
    if cleanup.get("fixture") != fixture or cleanup.get("identity") != identity:
        reasons.append("清理记录的 fixture 或 identity 与 evidence 不匹配")
    status = evidence.get("status")
    pending = evidence.get("pending")
    retained = evidence.get("retained_fixture")
    if status == "passed" and not pending and retained == "":
        expected = "recycled"
    elif status == "partially-verified" and pending and retained == fixture:
        expected = "retained"
    else:
        expected = None
        reasons.append("清理证据的场景状态、待验项与保留路径不一致")
    if expected is not None and cleanup.get("status") != expected:
        reasons.append(f"清理状态与场景结果不符：需要 {expected}，实际为 {cleanup.get('status')}")
    if cleanup.get("error") != "":
        reasons.append(f"清理记录含错误或缺少明确的无错误记录：{cleanup.get('error')}")
    return reasons


def evaluate(evidence: object, allow: frozenset[str], *, require_cleanup: bool = False) -> dict:
    reasons: list[str] = []
    if not isinstance(evidence, dict):
        reasons.append("evidence 必须是 JSON 对象")
        evidence = {}
    reasons.extend(_cleanup_reasons(evidence, require_cleanup))

    def read_list(field: str, valid_element) -> list:
        value = evidence.get(field, [])
        if not isinstance(value, list):
            reasons.append(f"{field} 必须是数组")
            return []
        if not all(valid_element(element) for element in value):
            reasons.append(f"{field} 包含无效条目")
            return []
        return value

    checks = read_list("checks", lambda row: isinstance(row, dict) and isinstance(row.get("name"), str))
    failed = read_list("failed", lambda name: isinstance(name, str))
    pending = read_list("pending", lambda name: isinstance(name, str))
    by_name = {row["name"]: row for row in checks}

    # A caller-supplied subset may narrow the waiver, never extend it.
    allow = TRAY_CHECKS & allow
    status = evidence.get("status")
    scenario_error = evidence.get("error")
    if status not in (None, "passed", "partially-verified") or scenario_error:
        reasons.append(f"场景未成功结束：{scenario_error or status}")
    complete = evidence.get("verification_complete") is True
    if pending and complete:
        reasons.append("待验项与完成验证标记相矛盾")

    duplicate_checks = sorted(
        name for name, count in _count(checks).items() if count > 1
    )
    if duplicate_checks:
        reasons.append(f"checks 中存在重复项：{', '.join(duplicate_checks)}")

    both = sorted(set(failed) & set(pending))
    if both:
        reasons.append(f"同一项同时出现在 failed 与 pending：{', '.join(both)}")

    # 托盘六项必须明确出现（checks 或 pending），缺失即阻断
    missing_tray = sorted(name for name in TRAY_CHECKS if name not in by_name and name not in pending)
    if missing_tray:
        reasons.append(f"缺少托盘检查记录（checks/pending 都没有）：{', '.join(missing_tray)}")

    # failed 明细一致性：每项必须在 checks 且 ok=false
    failed_not_in_checks = [name for name in failed if name not in by_name]
    if failed_not_in_checks:
        reasons.append(f"failed 中的项未出现在 checks：{', '.join(failed_not_in_checks)}")
    failed_marked_ok = [
        name for name in failed if name in by_name and by_name[name].get("ok") is not False
    ]
    if failed_marked_ok:
        reasons.append(f"failed 中的项在 checks 里不是 ok=false：{', '.join(failed_marked_ok)}")

    # checks 汇总一致性：ok=false 的项必须都在 failed
    checks_false = [name for name, row in by_name.items() if row.get("ok") is False]
    false_not_failed = [name for name in checks_false if name not in failed]
    if false_not_failed:
        reasons.append(
            f"checks 里 ok=false 但未计入 failed（明细与汇总不一致）：{', '.join(false_not_failed)}"
        )

    # checks 汇总一致性：ok=true 的项不得出现在 failed/pending
    checks_true = [name for name, row in by_name.items() if row.get("ok") is True]
    true_in_failed = [name for name in checks_true if name in failed]
    true_in_pending = [name for name in checks_true if name in pending]
    if true_in_failed:
        reasons.append(f"checks 里 ok=true 但同时计入 failed：{', '.join(true_in_failed)}")
    if true_in_pending:
        reasons.append(f"checks 里 ok=true 但同时计入 pending：{', '.join(true_in_pending)}")

    # checks 里无结论（ok 为空）的项必须计入 pending——真实驱动器对 pending 项
    # 会写 checks 条目但不带 ok；这类项不得悄悄消失，也不得计入 failed。
    invalid_ok = [
        name for name, row in by_name.items() if row.get("ok") is not None and not isinstance(row["ok"], bool)
    ]
    if invalid_ok:
        reasons.append(f"checks 里 ok 不是布尔值或空值：{', '.join(invalid_ok)}")
    checks_null = [name for name, row in by_name.items() if row.get("ok") is None]
    null_not_pending = [name for name in checks_null if name not in pending]
    if null_not_pending:
        reasons.append(
            f"checks 里无结论（ok 为空）但未计入 pending：{', '.join(null_not_pending)}"
        )

    unexpected_pending = [name for name in pending if name not in allow]
    if unexpected_pending:
        reasons.append(f"存在集合外的未验证项：{', '.join(unexpected_pending)}")

    missing_required = [name for name in REQUIRED_OK if name not in by_name]
    if missing_required:
        reasons.append(f"缺少关键项：{', '.join(missing_required)}")
    failed_required = [
        name for name in REQUIRED_OK if name in by_name and by_name[name].get("ok") is not True
    ]
    if failed_required:
        reasons.append(f"关键项未通过：{', '.join(failed_required)}")

    if failed:
        reasons.append(f"存在失败项：{', '.join(failed)}")

    present = set(by_name) | set(pending)
    missing_present = sorted(name for name in REQUIRED_PRESENT if name not in present)
    if missing_present:
        reasons.append(f"缺少必须记录的检查项：{', '.join(missing_present)}")

    allowed = not reasons
    accepted_pending = [name for name in pending if name in allow]
    # 托盘唯一性只有"归属层三项全部在 checks 里通过"才算取得阳性观察；
    # 任一项 pending 即视为未验证（不是失败，更不是通过）。
    primary_icon_positive_observation = all(
        by_name.get(name, {}).get("ok") is True for name in TRAY_OWNER_CHECKS
    )
    return {
        "allowed": allowed,
        # 放行只是"部分验证"；本轮不宣布 AC10 通过
        "verdict": "partial" if allowed else "blocked",
        "ac10_conclusion": "none",
        "failed": failed,
        "pending": pending,
        "accepted_pending": accepted_pending,
        "unexpected_pending": unexpected_pending,
        "missing_tray": missing_tray,
        "missing_required": missing_required,
        "failed_required": failed_required,
        "checks_false_not_in_failed": false_not_failed,
        "primary_icon_positive_observation": primary_icon_positive_observation,
        "verification_complete": complete and allowed and not pending,
        "real_untouched": by_name.get("real_data_untouched", {}).get("ok") is True,
        "reasons": reasons,
    }


def _count(checks: list[dict]) -> dict[str, int]:
    counts: dict[str, int] = {}
    for row in checks:
        name = row.get("name")
        if isinstance(name, str):
            counts[name] = counts.get(name, 0) + 1
    return counts


def ensure_utf8_stdio() -> None:
    """把标准输出/错误切到 UTF-8 并允许替换无法编码的字符。

    本脚本输出含中文诊断；GitHub-hosted Windows Runner 的控制台编码不是 UTF-8
    （cp1252 等），未处理时 `print` 会抛 UnicodeEncodeError 让步骤以 1 退出——
    判定本身没错，却把"输出编码"误报成"检查未通过"。这里只影响编码，不改判定。
    """
    for stream in (sys.stdout, sys.stderr):
        try:
            stream.reconfigure(encoding="utf-8", errors="replace")
        except (AttributeError, ValueError, OSError):
            # 被替换成非 TextIOWrapper（测试替身/重定向）时保持原样。
            continue


def main(argv: list[str] | None = None) -> int:
    ensure_utf8_stdio()
    parser = argparse.ArgumentParser(description="AC10 单实例 evidence 的放行判定（部分验证）")
    parser.add_argument("--evidence", required=True, help="evidence.json 路径")
    parser.add_argument(
        "--allow-pending",
        default="tray",
        help="允许 pending 的检查项集合：tray（默认托盘六项）/none/逗号分隔的已知托盘项名",
    )
    parser.add_argument("--json", action="store_true", help="以 JSON 输出结果")
    parser.add_argument("--require-cleanup", action="store_true", help="要求本轮产物包含独立清理收据")
    args = parser.parse_args(argv)

    raw = args.allow_pending.strip()
    if raw == "tray":
        allow = TRAY_CHECKS
    elif raw in ("", "none"):
        allow = frozenset()
    else:
        allow = frozenset(part.strip() for part in raw.split(",") if part.strip())
        unknown = sorted(allow - TRAY_CHECKS)
        if unknown:
            print(f"[ac10-evidence] 不允许放行非托盘待验项：{', '.join(unknown)}", file=sys.stderr)
            return 1

    path = Path(args.evidence)
    if not path.is_file():
        print(f"[ac10-evidence] 找不到 evidence：{path}", file=sys.stderr)
        return 1
    try:
        evidence = load_evidence(path)
    except (OSError, ValueError) as error:
        print(f"[ac10-evidence] evidence 解析失败：{error}", file=sys.stderr)
        return 1

    result = evaluate(evidence, allow, require_cleanup=args.require_cleanup)
    if args.json:
        print(json.dumps(result, ensure_ascii=False, indent=2))
    else:
        state = "部分验证（放行）" if result["allowed"] else "阻断"
        print(f"[ac10-evidence] {state}：{path}")
        print(f"  failed={len(result['failed'])} pending={len(result['pending'])}")
        print(
            f"  主进程图标阳性观察：{'有（探测范围内两次各找到 1 个）' if result['primary_icon_positive_observation'] else '无（记为未验证）'}"
        )
        if result["accepted_pending"]:
            print(f"  已知未验证项（不计为通过）：{', '.join(result['accepted_pending'])}")
        if result["unexpected_pending"]:
            print(f"  集合外未验证：{', '.join(result['unexpected_pending'])}")
        if result["reasons"]:
            for reason in result["reasons"]:
                print(f"  - {reason}")
        if result["allowed"]:
            print(
                "  结论：部分验证（ac10_conclusion=none）——存在未验证项，"
                "不得用作 AC10 已通过的结论；AC10 与 N12 保持开放。"
            )
    return 0 if result["allowed"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
