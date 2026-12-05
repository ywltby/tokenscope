"""合成正式包升级用的独立 LevelDB 来源，核对迁移结果与同意后的幂等性。"""
import argparse
import hashlib
import json
import ntpath
import struct
import sys
import tomllib
from pathlib import Path

MODES = ("legacy-wins", "toml-wins", "tombstone")
PREFIX = b"_http://tauri.localhost\x00\x01"
COLORS = {
    "input": "#D0214A", "output": "#187F9F",
    "cache_write": "#6844AB", "cache_read": "#3F8672",
}
PRESET = {"kind": "custom", "start": "2020-01-01T00:00", "end": "now"}
FILTERS = {"by": "model", "agent": "claude-code", "preset": PRESET, "rollupsMode": "detail_only"}


def varint(value):
    encoded = bytearray()
    while value >= 128:
        encoded.append((value & 127) | 128)
        value >>= 7
    encoded.append(value)
    return bytes(encoded)


def blob(value):
    return varint(len(value)) + value


def record(payload):
    # LevelDB FULL 物理记录。CRC-32C 与以太网 CRC32 不是同一多项式。
    crc = 0xFFFFFFFF
    for byte in b"\x01" + payload:
        crc ^= byte
        for _ in range(8):
            crc = (crc >> 1) ^ (0x82F63B78 if crc & 1 else 0)
    crc ^= 0xFFFFFFFF
    masked = (((crc >> 15) | (crc << 17)) + 0xA282EAD8) & 0xFFFFFFFF
    return struct.pack("<IHB", masked, len(payload), 1) + payload


def batch(first_sequence, changes):
    payload = bytearray(struct.pack("<QI", first_sequence, len(changes)))
    for key, value in changes:
        payload.extend(b"\x00" if value is None else b"\x01")
        payload.extend(blob(PREFIX + key.encode("ascii")))
        if value is not None:
            payload.extend(blob(b"\x01" + value.encode("utf-8")))
    return record(bytes(payload))


def build_leveldb(mode):
    if mode not in MODES:
        raise ValueError(f"未知 LevelDB 验收模式：{mode}")
    manifest = b"\x01" + blob(b"leveldb.BytewiseComparator") + bytes((2, 5, 3, 8, 4, 9, 9, 4))
    latest = [
        ("tokenscope-theme", "dark"),
        ("tokenscope-token-colors", json.dumps(COLORS, sort_keys=True)),
        ("tokenscope-view-filters", json.dumps(FILTERS, sort_keys=True)),
        ("tokenscope-tz", None if mode == "tombstone" else "UTC"),
    ]
    files = {
        "CURRENT": b"MANIFEST-000007\n",
        "MANIFEST-000007": record(manifest),
        # 未活跃日志含更高序号。若错误扫描全部日志，主题会变为 light。
        "000003.log": batch(30, [("tokenscope-theme", "light")]),
        "000004.log": batch(1, [("tokenscope-tz", "Asia/Tokyo")]),
        "000005.log": batch(6, latest),
    }
    zone = {"legacy-wins": "UTC", "toml-wins": "Asia/Shanghai", "tombstone": None}[mode]
    expected = {
        "timezone": zone,
        "ui": {
            "legacy_ui_prefs_migrated": True,
            "theme": "dark",
            "token_colors": COLORS,
            "view_filters": {
                "by": "model", "agent": "claude-code", "rollups_mode": "detail_only",
                # 规范化 TOML 写出非活跃预设的零值，与浏览器偏好对象不同。
                "preset": dict(PRESET, days=0, hours=0),
            },
        },
    }
    return files, expected


def snapshot(directory):
    return {
        path.name: {"sha256": hashlib.sha256(path.read_bytes()).hexdigest(), "mtime_ns": path.stat().st_mtime_ns}
        for path in sorted(directory.iterdir())
        if path.is_file()
    }


def verify(directory, settings_path, seed_path, expected):
    seed = json.loads(seed_path.read_text(encoding="utf-8"))
    actual = snapshot(directory)
    if actual != seed["leveldb_entries"] or sorted(p.name for p in directory.iterdir()) != sorted(actual):
        raise ValueError("旧 WebView2 LevelDB 的目录、字节或最后写入时间发生变化")
    settings_bytes = settings_path.read_bytes()
    settings = tomllib.loads(settings_bytes.decode("utf-8"))
    view = settings.get("ui", {})
    for field, want in expected["ui"].items():
        if view.get(field) != want:
            raise ValueError(f"迁移设置 ui.{field} 不一致：实际 {view.get(field)!r}，期望 {want!r}")
    if settings.get("timezone") != expected["timezone"]:
        raise ValueError(f"迁移设置 timezone 不一致：实际 {settings.get('timezone')!r}")
    return {
        "leveldb_entries": actual, "leveldb_unchanged": True,
        "migrated_preferences": expected, "settings_sha256": hashlib.sha256(settings_bytes).hexdigest(),
    }


def audit_path(value):
    if value.startswith("\\\\?\\"):
        value = value[4:]
    return ntpath.normcase(ntpath.normpath(value))


def read_observation(events, *, pid, start, click, end, objects, required_after):
    """仅用 Windows Security 4663 的内容访问事件核对同一 PID/文件/时段。"""
    objects = {audit_path(path) for path in objects}
    required = {audit_path(path) for path in required_after}
    if not (0 < pid and start < click < end and required and required <= objects):
        raise ValueError("审计范围缺少精确对象、阳性对照或启动/点击/结束时段")
    before, after = [], []
    for event in events:
        path = audit_path(event["path"])
        if event["pid"] != pid or path not in objects or not start <= event["tick"] <= end:
            continue
        if int(event["mask"], 0) & 1 == 0:  # FILE_READ_DATA / FILE_LIST_DIRECTORY
            continue
        (before if event["tick"] < click else after).append(event)
    observed = {audit_path(event["path"]) for event in after}
    return {
        "pass": not before and required <= observed,
        "pid": pid, "start_tick": start, "invoke_tick": click, "end_tick": end,
        "method": "Windows Security 4663/FILE_READ_DATA",
        "scope": sorted(objects), "before_click_reads": before, "after_click_reads": after,
        "positive_control": required <= observed, "missing_positive_paths": sorted(required - observed),
    }


def audit_main(argv):
    parser = argparse.ArgumentParser(description="以同一安装后进程的正反窗口核对 Windows 文件审计证据")
    parser.add_argument("--input", type=Path, required=True)
    args = parser.parse_args(argv)
    try:
        payload = json.loads(args.input.read_text(encoding="utf-8"))
        result = read_observation(payload["events"], **payload["scope"])
    except (OSError, ValueError, KeyError, TypeError) as exc:
        print(json.dumps({"pass": False, "detail": str(exc)}, ensure_ascii=True))
        return 1
    print(json.dumps(result, ensure_ascii=True, sort_keys=True))
    return 0


def main(argv=None):
    argv = sys.argv[1:] if argv is None else argv
    if argv[:1] == ["audit"]:
        return audit_main(argv[1:])
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("operation", choices=("seed", "verify"))
    parser.add_argument("--directory", type=Path, required=True)
    parser.add_argument("--mode", choices=MODES, required=True)
    parser.add_argument("--settings", type=Path)
    parser.add_argument("--seed", type=Path)
    args = parser.parse_args(argv)
    files, expected = build_leveldb(args.mode)
    try:
        if args.operation == "seed":
            args.directory.mkdir()
            for name, raw in files.items():
                with (args.directory / name).open("xb") as handle:
                    handle.write(raw)
            result = {"leveldb_entries": snapshot(args.directory), "expected": expected}
        else:
            if args.settings is None or args.seed is None:
                parser.error("verify 需要 --settings 与 --seed")
            result = verify(args.directory, args.settings, args.seed, expected)
        result["mode"] = args.mode
        print(json.dumps(result, ensure_ascii=True, sort_keys=True))
        return 0
    except (OSError, ValueError) as exc:
        print(str(exc), file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.stdout.reconfigure(encoding="utf-8")
    sys.stderr.reconfigure(encoding="utf-8")
    raise SystemExit(main())
