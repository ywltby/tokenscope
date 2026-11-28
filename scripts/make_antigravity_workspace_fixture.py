"""Build the two workspace rows of the synthetic native acceptance profile."""

from contextlib import closing
from pathlib import Path
import json
import sqlite3
import sys


def main():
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
