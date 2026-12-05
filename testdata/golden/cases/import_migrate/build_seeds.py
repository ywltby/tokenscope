"""Regenerate the wholly synthetic SQLite v1/v2 and CCS v20 inputs.

Run with Python 3 and the pinned unmodified v0.11.0 history.rs; output belongs
only to these two testdata case folders. Refuses to overwrite existing seeds.
"""
from __future__ import annotations

import datetime as dt
import json
from pathlib import Path
import re
import sqlite3
import sys

CASE_ROOT = Path(__file__).resolve().parent.parent
DAY = "2026-11-01"
OLD_BOUNDARY = DAY + "T06:00:00Z"
NOW = DAY + "T08:30:00Z"
MODEL = "claude-opus-4-7"
EXACT = "12144.004567890123456789"
ROUNDED = "12144.004567890124"
REQUEST_EXACT = "0.1234567890123456789"

EVENT_SQL = """
    INSERT INTO usage_events(
        event_key, app, ts_seconds, ts_nanos, model_raw, model_identity,
        identity_revision, session_id, record_id, project_key, session_initial_cwd,
        event_cwd, input_tokens, output_tokens, cache_write_tokens, cache_read_tokens,
        origin_rank, observed_at_utc, observed_at_seconds, observed_at_nanos,
        parser_revision
    ) VALUES (?, ?, ?, ?, ?, ?, 1, ?, ?, '/synthetic/legacy',
               '/synthetic/legacy', '/synthetic/legacy/src', ?, ?, ?, ?, 1,
               '1970-01-01T00:00:00Z', 0, 0, 8)
"""

CCS_SCHEMA = """
    PRAGMA user_version = 20;
    CREATE TABLE proxy_request_logs (
        request_id TEXT, app_type TEXT, provider_id TEXT, model TEXT,
        input_tokens INTEGER, output_tokens INTEGER, cache_read_tokens INTEGER,
        cache_creation_tokens INTEGER, created_at INTEGER, data_source TEXT,
        input_token_semantics INTEGER, total_cost_usd TEXT, status_code INTEGER
    );
    CREATE TABLE usage_daily_rollups (
        date TEXT, app_type TEXT, provider_id TEXT, model TEXT,
        request_count INTEGER, input_tokens INTEGER, output_tokens INTEGER,
        cache_read_tokens INTEGER, cache_creation_tokens INTEGER,
        input_token_semantics INTEGER, total_cost_usd TEXT
    );
"""

def utc_seconds(iso: str) -> int:
    return int(dt.datetime.fromisoformat(iso.replace("Z", "+00:00")).timestamp())

def schema_from_rust(source: str, revision: int) -> str:
    m = re.search(rf'(?s)const SCHEMA_V{revision}: &str = r"(.*?)";', source)
    if m is None:
        raise ValueError(f"cannot read pinned Rust history schema v{revision}")
    return m[1]

def create(path: Path) -> sqlite3.Connection:
    path.parent.mkdir(parents=True, exist_ok=True)
    with path.open("xb"):
        pass
    conn = sqlite3.connect(path)
    conn.executescript("PRAGMA page_size=4096; PRAGMA journal_mode=DELETE;")
    return conn

def manifest(case: str, queries: list[dict], imports: list[dict] | None = None) -> None:
    doc = {"sources": [], "ccs_imports": imports or [], "queries": queries}
    path = CASE_ROOT / case / "input" / "oracle-input.json"
    with path.open("x", encoding="utf-8", newline="\n") as f:
        f.write(json.dumps(doc, indent=2) + "\n")

def make_v1(v1: str) -> None:
    case = "import_migrate"
    with create(CASE_ROOT / case / "input/seed/history.db") as history:
        history.executescript(v1 + "\nPRAGMA user_version=1;")
        history.executemany(EVENT_SQL, [
            ("fixture-v1-codex", "codex", utc_seconds(DAY + "T05:30:01Z"), 500_000_000,
             "gpt-5.6", "gpt56", "fixture-v1-session", None, "17", "13", "1", "5"),
            ("fixture-v1-claude", "claude-code", utc_seconds(DAY + "T07:03:00Z"), 0,
             MODEL, MODEL, "fixture-v1-claude-session", "h1", "41", "9", "2", "8"),
        ])
        history.executemany("INSERT INTO history_meta VALUES (?,?)", [
            ("generation", "19"),
            ("created_utc", "2024-01-02T03:04:05Z"),
        ])
    history.close()
    manifest(case, [
        {"name":"v1_preserved_facts", "by":"agent", "drills":[
            {"name":"project", "project":"/synthetic/legacy"},
        ]},
        {"name":"v1_observed_at_backfill", "by":"day", "from":DAY, "to":DAY,
         "drills":[{"name":"same_day", "day":DAY}]},
    ])

def make_precision(v1: str, v2: str) -> None:
    case = "import_precision"
    base = CASE_ROOT / case / "input/seed"
    with create(base / "history.db") as history:
        history.executescript(v1 + "\n" + v2 + "\nPRAGMA user_version=2;")
        # This persisted history came from a revision-2 importer that wrote f64 text.
        history.execute("""
            INSERT INTO import_runs(id, logical_source, source_path, source_schema,
                started_utc, committed_utc, status, rollups_snapshotted, import_revision)
            VALUES (1, 'ccs', 'fixture://baseline/cc-switch.db', 'ccs-user-version-20',
                ?, '2026-11-01T06:00:01Z', 'committed', 1, 2)
        """, (OLD_BOUNDARY,))
        history.execute("""
            INSERT INTO ccs_daily_usage(id, logical_source, day, source_tz, app,
                provider_id, model, request_count, input_tokens, output_tokens,
                cache_write_tokens, cache_read_tokens, input_semantics,
                source_cost_usd, import_run_id, revision)
            VALUES (1, 'ccs', ?, 'UTC', 'claude-code', 'synthetic', ?,
                10, '1000', '100', '200', '300', 2, ?, 1, 7)
        """, (DAY, MODEL, ROUNDED))
        history.execute(EVENT_SQL, (
            "fixture-post-old-boundary", "claude-code", utc_seconds(DAY + "T07:00:00Z"), 0,
            MODEL, MODEL, "fixture-boundary-session", "post-old-boundary",
            "200", "20", "40", "60",
        ))
        history.executemany("INSERT INTO history_meta VALUES (?,?)", [
            ("generation", "2"),
            ("created_utc", "2024-01-02T03:04:05Z"),
        ])
    history.close()
    with create(base / "cc-switch.db") as ccs:
        ccs.executescript(CCS_SCHEMA)
        ccs.execute("""
            INSERT INTO proxy_request_logs VALUES
             ('fixture-proxy-request', 'claude', 'synthetic', 'claude-opus-4-7',
              83, 8, 21, 0, ?, 'proxy', 2, ?, 200)
        """, (utc_seconds("2026-10-31T23:30:00Z"), REQUEST_EXACT))
        ccs.execute("""
            INSERT INTO usage_daily_rollups VALUES
              (?, 'claude', 'synthetic', ?, 10, 1000, 100, 300, 200, 2, ?)
        """, (DAY, MODEL, EXACT))
    ccs.close()
    common = {"by":"model", "agent":"claude-code", "from":DAY, "to":DAY}
    manifest(case, [
        {"name":"reimport_preserves_coverage", **common, "drills":[
            {"name":"day_with_interposed_native", "day":DAY},
        ]},
        {"name":"same_rows_without_rollup", **common, "rollups":"detail_only"},
        {"name":"imported_proxy_origin", "by":"agent", "agent":"claude-code"},
    ], [{"path":"seed/cc-switch.db", "timezone":"UTC"}])

def main() -> None:
    if len(sys.argv) != 2:
        raise SystemExit("usage: build_seeds.py <pinned-v0.11.0-history.rs>")
    source = Path(sys.argv[1]).read_text(encoding="utf-8")
    v1 = schema_from_rust(source, 1)
    v2 = schema_from_rust(source, 2)
    make_v1(v1)
    make_precision(v1, v2)

if __name__ == "__main__":
    main()
