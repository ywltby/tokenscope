"""读取历史库的验收口径（安装/升级/卸载断言用）。

用法：
  python scripts/inspect_history.py <history.db>
      输出 `<requests> <input> <output> <projects>` 或 `absent`。token
      列按 --verify-manifest 同口径受检解析后累加（坏值逐条打到 stderr
      并退出 2，不做 SQLite SUM 的隐式 REAL 转换）。
  python scripts/inspect_history.py <history.db> --projects
      逐行输出去重后的 project_key（排序），供路径级断言使用。
  python scripts/inspect_history.py <history.db> --cwd
      逐行输出 `session_initial_cwd=<路径>`（去重非空、排序）与
      `event_cwd_nonnull=<n>`，供 cwd 元数据级断言使用（M06：三个
      cwd 字段都要验到，不只 project_key）。
  python scripts/inspect_history.py <history.db> --records
      按 record_id 排序逐行输出
      `record_id=..|project=..|session_initial_cwd=..|event_cwd=..|input=..|output=..`
      （缺值输出 NULL）——供**按请求身份逐条核对** cwd 字段与 NULL
      语义的断言使用（M06：DISTINCT 集合相等验不出单行改 NULL 或
      两条互换）。
  python scripts/inspect_history.py <history.db> --schema-version
      输出历史库结构版本（`PRAGMA user_version`）或 `absent`（库不存在）。
      升级编排用它判断这一跳是否发生了结构升级，从而决定是否必须有
      `history.db.backup-v<旧结构版本>`。
  python scripts/inspect_history.py <history.db> --verify-manifest <期望.json>
      N12/M06 严格校验：ZCode 按 (app, record_id) 匹配并比较 session_id，
      其他应用按 (app, session_id, record_id) 匹配。逐条比较 model_raw、
      project_key、session_initial_cwd、event_cwd 和四个 token 桶。
      NULL / 空字符串 / 字面 "NULL" 严格区分。缺失、额外、重复、空身份、
      任一字段错误都失败。
      退出码：0 = 完整通过；1 = 事实差异（JSON 结果打到 stdout）；
      2 = 打开/查询/参数/期望文件错误（消息打到 stderr）。
  stdout / stderr 固定使用 UTF-8，包括管道重定向；调用者应按 UTF-8 解码。
"""

from __future__ import annotations

import json
import sqlite3
import sys
from urllib.parse import quote


def open_readonly(db: str):
    # A-P3-3：路径段做百分号编码——路径含 "#" 会被当成 URI fragment 丢弃
    # （打开错误文件 → 报"不存在"），含 "%XX" 会被百分号解码（可能静默
    # 打开另一个文件）。
    encoded = quote(db)
    try:
        return sqlite3.connect(f"file:{encoded}?mode=ro", uri=True)
    except sqlite3.OperationalError:
        return None


VERIFY_SCHEMA_VERSION = 1
VERIFY_APPS = frozenset({
    "claude-code", "codex", "workbuddy", "workbuddy-ai",
    "antigravity-cli", "codebuddy-cli", "zcode", "deepseek-harness", "mimo",
    "qoder", "qoder-cn", "opencode",
})
TOKEN_FIELDS = ("input_tokens", "output_tokens", "cache_write_tokens", "cache_read_tokens")
METADATA_FIELDS = ("model_raw", "project_key", "session_initial_cwd", "event_cwd")
VERIFY_FIELDS = METADATA_FIELDS + TOKEN_FIELDS
VERIFY_COLUMNS = ("app", "session_id", "record_id") + VERIFY_FIELDS
U64_MAX = 18446744073709551615
U64_MAX_TEXT = str(U64_MAX)
# Go strings.TrimSpace uses Unicode White_Space. Python's default strip
# also removes U+001C–U+001F, which can be part of an exact ZCode request ID.
UNICODE_WHITE_SPACE = (
    "\t\n\v\f\r \u0085\u00a0\u1680"
    "\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a"
    "\u2028\u2029\u202f\u205f\u3000"
)


def diagnostic_value(raw):
    # TEXT-affinity columns can still contain a BLOB. Do not decode or dump
    # the invalid payload as though it were the expected string.
    return {"type": "blob"} if isinstance(raw, bytes) else raw


def parse_persisted_token(raw, identity, field, problems):
    """持久化的 token 列是受检十进制 TEXT；坏值按事实差异记录并返回 None。"""
    if not isinstance(raw, str):
        problems.append({"kind": "field", "identity": identity, "field": field,
                         "expected": "十进制 TEXT", "actual": diagnostic_value(raw)})
        return None
    if not raw or not raw.isascii() or not raw.isdigit():
        problems.append({"kind": "field", "identity": identity, "field": field,
                         "expected": "非负十进制", "actual": raw})
        return None
    # 先比较长度和值域，避免大于 Python 整数转换上限的腐坏列抛异常。
    digits = raw.lstrip("0") or "0"
    if (len(digits) > len(U64_MAX_TEXT)
            or len(digits) == len(U64_MAX_TEXT) and digits > U64_MAX_TEXT):
        problems.append({"kind": "field", "identity": identity, "field": field,
                         "expected": "u64 范围内", "actual": raw})
        return None
    return int(digits)


def event_identity(row):
    """校验身份及 ZCode 会话列的类型，返回应用自己的身份键。"""
    app = row.get("app")
    if type(app) is not str or app not in VERIFY_APPS:
        raise ValueError(f"app 非法: {app!r}")
    record = row.get("record_id")
    if type(record) is not str or not record:
        raise ValueError(f"{app} 的 record_id 非法: {record!r}")
    session = row.get("session_id")
    if app == "zcode":
        if not record.strip(UNICODE_WHITE_SPACE) or "\x00" in record:
            raise ValueError(f"{app} 的 record_id 非法: {record!r}")
        try:
            record.encode("utf-8")
        except UnicodeEncodeError as exc:
            raise ValueError(f"{app} 的 record_id 不是 UTF-8 文本: {record!r}") from exc
        key = (app, record)
        if "session_id" not in row:
            raise ValueError(f"{key!r} 缺少 session_id")
        if session is not None and type(session) is not str:
            raise ValueError(f"{key!r} 的 session_id 类型非法: {type(session).__name__}")
        return key
    if type(session) is not str or not session:
        raise ValueError(f"{app} 请求 {record!r} 的 session_id 非法: {session!r}")
    return app, session, record


class IdentityError(ValueError):
    def __init__(self, kind, detail):
        super().__init__(detail)
        self.kind = kind


def index_events(rows, label):
    """按业务身份索引，区分非法身份和重复事实。"""
    result = {}
    for row in rows:
        try:
            key = event_identity(row)
        except ValueError as exc:
            raise IdentityError("invalid_identity", f"{label}: {exc}") from exc
        if key in result:
            raise IdentityError("duplicate_identity", f"{label}: duplicate identity {key!r}")
        result[key] = row
    return result


def compare_events(actual_rows, expected_rows):
    """逐字段比较，返回问题列表。"""
    return reconcile_events(actual_rows, expected_rows)[1]


def reconcile_events(actual_rows, expected_rows):
    """返回实际事实索引与逐字段问题，成功时索引可直接用于汇总。"""
    try:
        actual = index_events(actual_rows, "actual")
        expected = index_events(expected_rows, "expected")
    except IdentityError as exc:
        return {}, [{"kind": exc.kind, "detail": str(exc)}]
    problems = []
    for key in sorted(expected.keys() - actual.keys()):
        problems.append({"kind": "missing", "identity": key})
    for key in sorted(actual.keys() - expected.keys()):
        problems.append({"kind": "unexpected", "identity": key})
    for key in sorted(expected.keys() & actual.keys()):
        fields = ("session_id",) + VERIFY_FIELDS if key[0] == "zcode" else VERIFY_FIELDS
        for field in fields:
            if actual[key][field] != expected[key][field]:
                problems.append({"kind": "field", "identity": key, "field": field,
                                 "expected": expected[key][field],
                                 "actual": diagnostic_value(actual[key][field])})
    return actual, problems


def load_expected(path):
    """读取并校验期望文件（版本 / 类型 / 身份 / token 范围）。"""
    with open(path, encoding="utf-8") as fh:
        payload = json.load(fh)
    if not isinstance(payload, dict) or payload.get("schema_version") != VERIFY_SCHEMA_VERSION:
        raise ValueError("期望文件 schema_version 必须为 1")
    events = payload.get("events")
    if not isinstance(events, list) or not events:
        raise ValueError("期望文件必须包含非空 events 数组")
    result = []
    for ev in events:
        if not isinstance(ev, dict):
            raise ValueError("期望事件必须是对象")
        try:
            identity = event_identity(ev)
        except ValueError as exc:
            raise ValueError(f"期望事件 {exc}") from exc
        row = {name: ev.get(name) for name in VERIFY_COLUMNS}
        for field in TOKEN_FIELDS:
            value = row[field]
            if type(value) is not int or not 0 <= value <= U64_MAX:
                raise ValueError(f"期望事件 {identity} 的 {field} 非法: {value!r}")
        # JSON escapes may decode to a lone surrogate even when the input
        # file itself is valid UTF-8. Reject it before emitting diagnostics.
        for field in ("session_id", "record_id") + METADATA_FIELDS:
            value = row[field]
            if value is None:
                continue
            if type(value) is not str:
                raise ValueError(f"期望事件 {identity!r} 的 {field} 类型非法")
            try:
                value.encode("utf-8")
            except UnicodeEncodeError as exc:
                raise ValueError(f"期望事件 {identity!r} 的 {field} 不是有效 UTF-8 文本") from exc
        result.append(row)
    return result


def run_verify_manifest(db_path, expected_path) -> int:
    """严格校验；stdout 输出带版本的 JSON 结果，退出码 0/1/2。"""
    result = {"schema_version": VERIFY_SCHEMA_VERSION, "ok": False, "expected_file": str(expected_path),
              "problems": [], "summary": None}
    try:
        expected_rows = load_expected(expected_path)
    except (OSError, ValueError, json.JSONDecodeError) as exc:
        print(json.dumps(result, ensure_ascii=False, indent=2))
        print(f"期望文件错误: {exc}", file=sys.stderr)
        return 2
    try:
        con = open_readonly(db_path)
        if con is None:
            print(json.dumps(result, ensure_ascii=False, indent=2))
            print(f"历史库不存在: {db_path}", file=sys.stderr)
            return 2
        try:
            tables = {r[0] for r in con.execute(
                "SELECT name FROM sqlite_master WHERE type='table'").fetchall()}
            if "usage_events" not in tables:
                print(json.dumps(result, ensure_ascii=False, indent=2))
                print("历史库缺少 usage_events 表", file=sys.stderr)
                return 2
            con.execute("BEGIN")
            actual_rows = con.execute(
                f"SELECT {', '.join(VERIFY_COLUMNS)} FROM usage_events"
            ).fetchall()
        finally:
            if con.in_transaction:
                con.execute("ROLLBACK")
            con.close()
    except sqlite3.Error as exc:
        print(json.dumps(result, ensure_ascii=False, indent=2))
        print(f"历史库打开/查询失败: {exc}", file=sys.stderr)
        return 2
    normalized = []
    parse_problems = []
    for i, row in enumerate(actual_rows):
        record = dict(zip(VERIFY_COLUMNS, row))
        try:
            identity = event_identity(record)
        except ValueError:
            # 读库错误优先于事实差异。坏身份稍后定位，本阶段仍检查 token。
            identity = {"row": i}
        tokens = {}
        bad = False
        for field in TOKEN_FIELDS:
            value = parse_persisted_token(record[field], identity, field,
                                          parse_problems)
            tokens[field] = value
            bad = bad or value is None
        if not bad:
            record.update(tokens)
            normalized.append(record)
    if parse_problems:
        # N09/R04：持久 token 的类型/范围错误属于读取阶段失败 → 退出码 2。
        result["problems"].extend(parse_problems)
        print(json.dumps(result, ensure_ascii=False, indent=2))
        return 2
    verified, result["problems"] = reconcile_events(normalized, expected_rows)
    if result["problems"]:
        print(json.dumps(result, ensure_ascii=False, indent=2))
        return 1
    result["ok"] = True
    result["summary"] = {
        "requests": len(verified),
        "input": sum(r["input_tokens"] for r in verified.values()),
        "output": sum(r["output_tokens"] for r in verified.values()),
        "projects": len({r["project_key"] for r in verified.values()}),
    }
    print(json.dumps(result, ensure_ascii=False, indent=2))
    return 0


def main() -> int:
    argv = sys.argv[1:]
    if "--schema-version" in argv:
        rest = [a for a in argv if a != "--schema-version"]
        if len(rest) != 1:
            print(__doc__)
            return 2
        con = open_readonly(rest[0])
        if con is None:
            print("absent")
            return 0
        try:
            print(con.execute("PRAGMA user_version").fetchone()[0])
        except sqlite3.DatabaseError as exc:
            print(f"无法按 SQLite 打开 {rest[0]}: {exc}", file=sys.stderr)
            return 2
        finally:
            con.close()
        return 0
    if "--verify-manifest" in argv:
        idx = argv.index("--verify-manifest")
        rest = argv[:idx] + argv[idx + 1:]
        if len(rest) != 2:
            print(__doc__)
            return 2
        return run_verify_manifest(rest[0], rest[1])
    args = [a for a in argv if a not in ("--projects", "--cwd", "--records")]
    modes = [a for a in argv if a in ("--projects", "--cwd", "--records")]
    records_mode = "--records" in modes
    cwd_mode = "--cwd" in modes
    projects_mode = "--projects" in modes
    if len(args) != 1:
        print(__doc__)
        return 2
    con = open_readonly(args[0])
    if con is None:
        # 缺库：默认模式打 absent 哨兵；行式模式不输出——严格按行比较的
        # 断言不会把一个空行当成记录。
        if modes == []:
            print("absent")
        return 0
    try:
        tables = {
            r[0]
            for r in con.execute(
                "SELECT name FROM sqlite_master WHERE type='table'"
            ).fetchall()
        }
        if "usage_events" not in tables:
            if modes == []:
                print("absent")
            return 0
        if records_mode:
            # NULL 与空串必须区分显示——验收断言依赖这一语义（空串显示为空）。
            def show(v):
                return "NULL" if v is None else v

            rows = con.execute(
                "SELECT record_id, project_key, session_initial_cwd, event_cwd, "
                "input_tokens, output_tokens FROM usage_events "
                "WHERE record_id IS NOT NULL AND record_id <> '' ORDER BY record_id"
            ).fetchall()
            for rid, proj, sic, ecwd, inp, outp in rows:
                print(
                    f"record_id={rid}|project={show(proj)}"
                    f"|session_initial_cwd={show(sic)}"
                    f"|event_cwd={show(ecwd)}"
                    f"|input={inp}|output={outp}"
                )
            return 0
        if cwd_mode:
            sics = sorted(
                {
                    r[0]
                    for r in con.execute(
                        "SELECT DISTINCT session_initial_cwd FROM usage_events "
                        "WHERE session_initial_cwd IS NOT NULL"
                    ).fetchall()
                }
            )
            for v in sics:
                print(f"session_initial_cwd={v}")
            ecwd_nonnull = con.execute(
                "SELECT COUNT(*) FROM usage_events WHERE event_cwd IS NOT NULL"
            ).fetchone()[0]
            print(f"event_cwd_nonnull={ecwd_nonnull}")
            return 0
        if projects_mode:
            for (project,) in con.execute(
                "SELECT DISTINCT project_key FROM usage_events "
                "WHERE project_key IS NOT NULL ORDER BY project_key"
            ).fetchall():
                print(project)
            return 0
        # 与 --verify-manifest 同口径的受检解析后累加（Python int 无精度
        # 损失）：SQLite 的 SUM 对 TEXT 列遇 u64 规模会隐式转 REAL 丢精度、
        # 坏值静默计 0——默认汇总同样只信受检值，坏值退出 2（E-P3-1）。
        rows = con.execute(
            "SELECT input_tokens, output_tokens, project_key FROM usage_events"
        ).fetchall()
        total_in = 0
        total_out = 0
        projects = set()
        problems = []
        for i, (inp, outp, project) in enumerate(rows):
            identity = {"row": i}
            v_in = parse_persisted_token(inp, identity, "input_tokens", problems)
            v_out = parse_persisted_token(outp, identity, "output_tokens", problems)
            if v_in is not None:
                total_in += v_in
            if v_out is not None:
                total_out += v_out
            if project is not None:
                projects.add(project)
        if problems:
            for problem in problems:
                print(json.dumps(problem, ensure_ascii=False), file=sys.stderr)
            return 2
        print(f"{len(rows)} {total_in} {total_out} {len(projects)}")
        return 0
    except sqlite3.DatabaseError as exc:
        # A-P3-4：非数据库文件（如 "not a db"）明确报错退出 2，不打 traceback。
        # C-P3：表检查之后的模式查询同样可能抛 malformed，全部收进同一守卫。
        print(f"无法按 SQLite 打开 {args[0]}: {exc}", file=sys.stderr)
        return 2
    finally:
        con.close()


if __name__ == "__main__":
    # Windows Python 3.12 的重定向管道可能使用系统编码；中文诊断写入
    # stdout 会抛 UnicodeEncodeError 并覆盖退出码，stderr 则可能被转义。
    # 在任何输出前固定协议编码，不依赖调用者的 locale/PYTHONIOENCODING。
    sys.stdout.reconfigure(encoding="utf-8")
    sys.stderr.reconfigure(encoding="utf-8")
    sys.exit(main())
