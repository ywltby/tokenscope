package sqliteengine

import (
	"errors"
	"strings"
	"testing"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/ext/fts5"
	"github.com/ncruces/go-sqlite3/ext/serdes"
)

func TestOpenSnapshotReadOnlyCleansUpOnError(t *testing.T) {
	db, err := sqlite3.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Exec("CREATE TABLE witness (value TEXT NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	raw, err := serdes.Serialize(db, "main")
	if err != nil {
		t.Fatal(err)
	}

	const flags = sqlite3.OPEN_READONLY | sqlite3.OPEN_URI
	injected := errors.New("injected snapshot failure")
	assertGone := func(t *testing.T, uri string) {
		t.Helper()
		closed, err := sqlite3.OpenFlags(uri, flags)
		if closed != nil {
			closed.Close()
		}
		if !errors.Is(err, sqlite3.CANTOPEN) {
			t.Fatalf("temporary reader name remains accessible: %v", err)
		}
		t.Log("verified reader name cannot be opened after release")
	}
	for _, stage := range []string{"open", "configure", "close"} {
		t.Run(stage, func(t *testing.T) {
			var uri string
			opener := func(name string, gotFlags sqlite3.OpenFlag) (*sqlite3.Conn, error) {
				uri = name
				if gotFlags != flags {
					t.Fatalf("snapshot open flags=%v, want %v", gotFlags, flags)
				}
				conn, err := sqlite3.OpenFlags(uri, gotFlags)
				if err != nil {
					t.Fatalf("reader registration unavailable while opening: %v", err)
				}
				if stage == "open" {
					conn.Close()
					return nil, injected
				}
				return conn, nil
			}
			configure := func(conn *sqlite3.Conn) error {
				if stage == "configure" {
					return injected
				}
				return configureSnapshot(conn)
			}
			snap, err := openSnapshotReadOnly(raw, opener, configure)
			if stage == "close" {
				if err != nil {
					t.Fatal(err)
				}
				if err := snap.Close(); err != nil {
					t.Fatal(err)
				}
			} else if snap != nil || !errors.Is(err, injected) {
				t.Fatalf("snapshot=%v err=%v, want injected failure", snap, err)
			}
			assertGone(t, uri)
		})
	}
}

func TestSnapshotRejectsSameNameVirtualTable(t *testing.T) {
	const query = "SELECT value FROM history_meta WHERE key = 'generation'"
	builder, err := sqlite3.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer builder.Close()
	if err := fts5.Register(builder); err != nil {
		t.Fatalf("register test-only FTS5 for fixture: %v", err)
	}
	if err := builder.Exec("CREATE VIRTUAL TABLE history_meta USING fts5(key, value); " +
		"INSERT INTO history_meta VALUES ('generation', 'synthetic');"); err != nil {
		t.Fatalf("create same-name virtual table: %v", err)
	}
	snapshot := serializeSnapshot(t, builder)
	if err := fts5.Register(snapshot.conn); err != nil {
		t.Fatalf("register test-only FTS5 on the snapshot: %v", err)
	}
	assertNoVTab(t, snapshot, query, "synthetic")
}

func TestDefaultSnapshotRejectsBuiltinVirtualTable(t *testing.T) {
	builder, err := sqlite3.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer builder.Close()
	if err := builder.Exec("CREATE TABLE witness (value TEXT NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	snapshot := serializeSnapshot(t, builder)
	assertNoVTab(t, snapshot, "SELECT value FROM json_each('[1]')", "1")
}

func serializeSnapshot(t *testing.T, builder *sqlite3.Conn) *Snapshot {
	t.Helper()
	raw, err := serdes.Serialize(builder, "main")
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := OpenSnapshotReadOnly(raw)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := snapshot.Close(); err != nil {
			t.Errorf("snapshot close: %v", err)
		}
	})
	return snapshot
}

func assertNoVTab(t *testing.T, snapshot *Snapshot, query, expected string) {
	t.Helper()
	// The only difference between the control and the production query is the
	// prepare flag. Both use the already configured, immutable connection.
	control, tail, err := snapshot.conn.Prepare(query)
	if err != nil {
		t.Fatalf("control prepare: %v", err)
	}
	if tail != "" || !control.Step() || control.ColumnText(0) != expected {
		got, stepErr := control.ColumnText(0), control.Err()
		control.Close()
		t.Fatalf("control read=%q, error=%v, trailing SQL=%q, want %q", got, stepErr, tail, expected)
	}
	if err := control.Close(); err != nil {
		t.Fatalf("close control statement: %v", err)
	}
	if _, err := snapshot.QueryString(query); err == nil ||
		strings.Contains(err.Error(), "no such module") ||
		!strings.Contains(err.Error(), "no such table") {
		t.Fatalf("PREPARE_NO_VTAB must hide a working virtual table, got %v", err)
	}
	t.Logf("same-connection control returned %q, production PREPARE_NO_VTAB rejected the query", expected)
}
