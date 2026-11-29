"""Build the synthetic Antigravity workspace or specific native model fixture."""

from contextlib import closing
from pathlib import Path
import json
import sqlite3
import sys


def length_field(number, value):
    # Fixture fields and values fit in at most two tag bytes and one length byte.
    tag = (number << 3) | 2
    assert 0 <= tag < 16384 and len(value) < 128
    tag_bytes = bytes((tag,)) if tag < 128 else bytes(((tag & 127) | 128, tag >> 7))
    return tag_bytes + bytes((len(value),)) + value


def create_native_model_fixture(database):
    if database.name != "agy-fixture-child.db" or database.parent.parts[-3:] != (
        "sources",
        "antigravity-cli",
        "conversations",
    ):
        raise ValueError("unexpected native model fixture destination")
    # The PowerShell caller preflights the database and all sidecars. Never
    # overwrite an existing database even if this helper is invoked separately.
    with database.open("xb"):
        pass
    with closing(sqlite3.connect(database)) as connection, connection:
        connection.execute(
            "CREATE TABLE steps (idx INTEGER PRIMARY KEY, step_type INTEGER, metadata BLOB)"
        )
        connection.execute("CREATE TABLE gen_metadata (idx INTEGER PRIMARY KEY, data BLOB)")
        connection.execute(
            "INSERT INTO steps VALUES (?, ?, ?)", (0, 15, length_field(20, b"\x18\x07"))
        )
        preferred = length_field(21, b"claude-sonnet-4-5")
        fallback = length_field(19, b"synthetic-fallback-decoy")
        orphan = length_field(21, b"synthetic-orphan-decoy")
        connection.executemany(
            "INSERT INTO gen_metadata VALUES (?, ?)",
            [(0, length_field(1, orphan)), (7, length_field(1, fallback + preferred))],
        )


def main():
    if len(sys.argv) == 3 and sys.argv[1] == "--native-model":
        create_native_model_fixture(Path(sys.argv[2]))
        return
    database = Path(sys.argv[1])
    if database.name != "conversation_summaries.db" or database.parent.name != "antigravity-cli":
        raise ValueError("unexpected Antigravity fixture destination")
    with closing(sqlite3.connect(database)) as connection, connection:
        connection.execute(
            "CREATE TABLE IF NOT EXISTS conversation_summaries ("
            "conversation_id TEXT PRIMARY KEY, workspace_uris TEXT NOT NULL, title TEXT NOT NULL)"
        )
        connection.execute("DELETE FROM conversation_summaries")
        connection.executemany(
            "INSERT INTO conversation_summaries VALUES (?, ?, ?)",
            [
                (session, json.dumps(["file:///C:/acceptance/workspace/tokenscope"]), "synthetic title")
                for session in ("agy-fixture-main", "agy-fixture-child")
            ],
        )


if __name__ == "__main__":
    main()
