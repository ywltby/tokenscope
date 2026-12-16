//go:build windows

package zcode

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ncruces/go-sqlite3"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

type fixtureLedgerFact struct {
	id                                   string
	input, output, cacheWrite, cacheRead uint64
}

var mainFixtureLedger = []fixtureLedgerFact{
	{"A", 500, 100, 200, 300},
	{"C", 40, 3, 0, 0},
}

// Only read a detached synthetic copy. mode=ro keeps WAL enabled so SQLite
// actually validates the on-disk log rather than treating it as immutable.
func nativeFixtureLedger(path string) (rows []fixtureLedgerFact, err error) {
	pathURL := url.URL{Path: filepath.ToSlash(path)}
	conn, err := sqlite3.OpenFlags("file:"+pathURL.EscapedPath()+"?mode=ro", sqlite3.OPEN_READONLY|sqlite3.OPEN_URI)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, conn.Close()) }()
	stmt, _, err := conn.Prepare(`
		SELECT (SELECT integrity_check FROM pragma_integrity_check),
			id, input_tokens-cache_creation_input_tokens-cache_read_input_tokens,
			output_tokens, cache_creation_input_tokens, cache_read_input_tokens
		FROM model_usage
		WHERE status IN ('completed','cancelled','error') AND input_tokens+output_tokens>0
		ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, stmt.Close()) }()
	for stmt.Step() {
		if integrity := stmt.ColumnText(0); integrity != "ok" {
			return nil, fmt.Errorf("native SQLite integrity_check=%q", integrity)
		}
		rows = append(rows, fixtureLedgerFact{stmt.ColumnText(1), uint64(stmt.ColumnInt64(2)), uint64(stmt.ColumnInt64(3)),
			uint64(stmt.ColumnInt64(4)), uint64(stmt.ColumnInt64(5))})
	}
	return rows, stmt.Err()
}

func checkFixtureLedgerAgainstSQLite(t *testing.T, source, oracle string, want []fixtureLedgerFact) {
	t.Helper()
	rows, err := nativeFixtureLedger(oracle)
	if err != nil || !slices.Equal(rows, want) {
		t.Fatalf("native read-only SQLite facts = %+v, want %+v: %v", rows, want, err)
	}
	dir := filepath.Dir(source)
	before := fixtureState(t, dir)
	got, err := readFixture(t, source, MaxRoundEvents, MaxRoundBytes)
	if len(before) != 2 || !reflect.DeepEqual(before, fixtureState(t, dir)) {
		t.Fatal("adapter modified a source member or created a sidecar")
	}
	if err != nil {
		t.Fatalf("adapter refused native SQLite facts %+v: %v", rows, err)
	}
	actual := make([]fixtureLedgerFact, 0, len(got.Events))
	for _, e := range got.Events {
		if e.SourcePath != strings.ToLower(source) {
			t.Fatalf("wrong protected source identity: %q", e.SourcePath)
		}
		actual = append(actual, fixtureLedgerFact{e.RecordID, e.InputTokens, e.OutputTokens, e.CacheWriteTokens, e.CacheReadTokens})
	}
	slices.SortFunc(actual, func(a, b fixtureLedgerFact) int { return strings.Compare(a.id, b.id) })
	if !slices.Equal(actual, rows) {
		t.Fatalf("adapter facts = %+v, native SQLite = %+v", actual, rows)
	}
}

func checkRolledBackWAL(t *testing.T, path string, wantBadFirst bool) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) < 32 {
		t.Fatalf("missing spilled WAL: size %d, error %v", len(raw), err)
	}
	var order binary.ByteOrder
	switch binary.BigEndian.Uint32(raw) {
	case 0x377f0682:
		order = binary.LittleEndian
	case 0x377f0683:
		order = binary.BigEndian
	default:
		t.Fatal("spill did not produce a recognized WAL")
	}
	pageSize := int(binary.BigEndian.Uint32(raw[8:]))
	if pageSize < 512 || pageSize > 65536 || pageSize&(pageSize-1) != 0 {
		t.Fatalf("unexpected WAL page size: %d", pageSize)
	}
	var left, right uint32
	fold := func(data []byte) {
		for i := 0; i < len(data); i += 8 {
			left += order.Uint32(data[i:]) + right
			right += order.Uint32(data[i+4:]) + left
		}
	}
	matches := func(p []byte) bool {
		return binary.BigEndian.Uint32(p) == left && binary.BigEndian.Uint32(p[4:]) == right
	}
	fold(raw[:24])
	if !matches(raw[24:32]) {
		t.Fatal("spilled WAL header checksum invalid")
	}
	var prefix int
	for offset, frameSize := 32, 24+pageSize; offset+frameSize <= len(raw); offset += frameSize {
		f := raw[offset : offset+frameSize]
		if !bytes.Equal(f[8:16], raw[16:24]) || binary.BigEndian.Uint32(f) == 0 {
			t.Fatalf("unexpected salt or page before same-salt checksum failure at %d", offset)
		}
		fold(f[:8])
		fold(f[24:])
		if !matches(f[16:24]) {
			if (prefix == 0) != wantBadFirst {
				t.Fatalf("unexpected checksum failure after %d valid uncommitted frames at %d (want first frame invalid=%t)", prefix, offset, wantBadFirst)
			}
			if wantBadFirst {
				for pos := offset; pos+frameSize <= len(raw); pos += frameSize {
					fields := raw[pos : pos+24]
					if !bytes.Equal(fields[8:16], raw[16:24]) {
						break
					}
					if binary.BigEndian.Uint32(fields) == 0 || binary.BigEndian.Uint32(fields[4:8]) != 0 {
						t.Fatalf("WAL fixture has invalid page number or a commit marker at %d", pos)
					}
				}
			}
			t.Logf("WAL has %d bytes and %d valid uncommitted frames before same-salt checksum failure at %d", len(raw), prefix, offset)
			return
		}
		if binary.BigEndian.Uint32(f[4:8]) != 0 {
			t.Fatalf("unexpected commit after two rollbacks at %d", offset)
		}
		prefix++
	}
	t.Fatalf("%d frames without a full same-salt checksum failure", prefix)
}

func TestLedgerReadsCheckedMainAfterTwoWALRollbacks(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	writer := filepath.Join(root, "writer.sqlite")
	createFixture(t, writer, fixtureDDL(t))
	conn, err := sqlite3.Open(writer)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Config(sqlite3.DBCONFIG_NO_CKPT_ON_CLOSE, true); err != nil {
		t.Fatal(err)
	}
	if err := conn.Exec("PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; PRAGMA wal_checkpoint(TRUNCATE); PRAGMA cache_size=8; PRAGMA cache_spill=ON;"); err != nil {
		t.Fatal(err)
	}
	mainImage, err := os.ReadFile(writer)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Exec(`
		BEGIN;
		UPDATE model_usage SET input_tokens=999999 WHERE id='A';
		WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<120)
		INSERT INTO message SELECT printf('first-rollback-%d', i), zeroblob(8192) FROM n;
		ROLLBACK;
		BEGIN;
		UPDATE model_usage SET input_tokens=888888 WHERE id='A';
		WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<13)
		INSERT INTO message SELECT printf('second-rollback-%d', i), zeroblob(8192) FROM n;
		ROLLBACK;
	`); err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if after, err := os.ReadFile(writer); err != nil || !bytes.Equal(after, mainImage) {
		t.Fatalf("double rollback changed the checkpointed main bytes: %v", err)
	}
	checkRolledBackWAL(t, writer+"-wal", false)
	dir := filepath.Join(root, "source")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	source, oracle := filepath.Join(dir, "db.sqlite"), filepath.Join(root, "oracle.sqlite")
	copyLedgerFixture(t, writer, source, "", "-wal")
	copyLedgerFixture(t, writer, oracle, "", "-wal")
	checkFixtureLedgerAgainstSQLite(t, source, oracle, mainFixtureLedger)
}

const abandonedJournalExitCode = 23

// The child must exit without running SQLite's rollback-on-close path.
func TestWriteAbandonedZCodeJournal(t *testing.T) {
	args := os.Args
	if len(args) != 6 || args[2] != "--" || args[3] != "zcode-abandon-journal" {
		return // only enabled by abandonFixtureJournal
	}
	path, scenario := args[4], args[5]
	requireZCodeFixtureDB(t, path, "source")
	mode := "DELETE"
	switch scenario {
	case "cold_persist":
		mode = "PERSIST"
	case "cold_delete", "hot":
	default:
		t.Fatalf("unknown journal fixture: %s", scenario)
	}
	conn, err := sqlite3.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	pragma, _, err := conn.Prepare("PRAGMA journal_mode=" + mode)
	if err != nil {
		t.Fatal(err)
	}
	if !pragma.Step() || !strings.EqualFold(pragma.ColumnText(0), mode) {
		t.Fatalf("SQLite did not enter journal_mode=%s: %v", mode, pragma.Err())
	}
	if err := pragma.Close(); err != nil {
		t.Fatal(err)
	}
	spill := "OFF"
	if scenario == "hot" {
		spill = "ON"
	}
	if err := conn.Exec("PRAGMA synchronous=FULL; PRAGMA cache_size=8; PRAGMA cache_spill=" + spill + `;
		BEGIN IMMEDIATE;
		UPDATE model_usage SET input_tokens=999999 WHERE id='A';
	`); err != nil {
		t.Fatal(err)
	}
	if scenario == "hot" {
		if err := conn.Exec(`
			WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<96)
			INSERT INTO message SELECT printf('dirty-%d', i), zeroblob(8192) FROM n;
		`); err != nil {
			t.Fatal(err)
		}
	}
	os.Exit(abandonedJournalExitCode)
}

func abandonFixtureJournal(t *testing.T, scenario string) (source, oracle string) {
	t.Helper()
	root := testutil.RecycledTempDir(t)
	dir := filepath.Join(root, "source")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	source, oracle = filepath.Join(dir, "db.sqlite"), filepath.Join(root, "oracle.sqlite")
	createFixture(t, source, fixtureDDL(t))
	main, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestWriteAbandonedZCodeJournal$", "--", "zcode-abandon-journal", source, scenario)
	out, err := child.CombinedOutput()
	if e, ok := err.(*exec.ExitError); !ok || e.ExitCode() != abandonedJournalExitCode {
		t.Fatalf("journal fixture child did not reach abrupt exit: %v, %s", err, out)
	}
	journal, err := os.ReadFile(source + "-journal")
	if err != nil || len(journal) < 512 {
		t.Fatalf("child did not leave a rollback journal: size %d, error %v", len(journal), err)
	}
	after, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	switch scenario {
	case "hot":
		if !bytes.HasPrefix(journal, []byte{0xd9, 0xd5, 0x05, 0xf9, 0x20, 0xa1, 0x63, 0xd7}) || bytes.Equal(after, main) {
			t.Fatalf("expected a durable journal header and a spilled dirty main database: header %x", journal[:28])
		}
	default:
		var cleared [28]byte
		if journal[0] != 0 || bytes.Equal(journal[:28], cleared[:]) || !bytes.Equal(after, main) {
			t.Fatalf("expected inactive journal with metadata and an unchanged main database: header %x", journal[:28])
		}
	}
	t.Logf("%s left %d bytes, journal first byte %#02x", scenario, len(journal), journal[0])
	copyLedgerFixture(t, source, oracle, "", "-journal")
	return source, oracle
}

func TestLedgerReadsAfterAbandonedInactiveJournal(t *testing.T) {
	for _, mode := range []string{"cold_persist", "cold_delete"} {
		t.Run(mode, func(t *testing.T) {
			source, oracle := abandonFixtureJournal(t, mode)
			// The whole-file reader intentionally retains its strict contract.
			if snapshot, err := sqliteengine.CaptureReadOnly(source, 1<<20); snapshot != nil || !errors.Is(err, sqliteengine.ErrHotJournal) {
				if snapshot != nil {
					snapshot.Close()
				}
				t.Fatalf("whole-file reader changed its journal policy: %v", err)
			}
			if _, err := sqliteengine.ReadFrozenUserVersion(source); !errors.Is(err, sqliteengine.ErrHotJournal) {
				t.Fatalf("version probe changed its journal policy: %v", err)
			}
			checkFixtureLedgerAgainstSQLite(t, source, oracle, mainFixtureLedger)
		})
	}
}

func TestLedgerDefersAbandonedHotJournalWithoutRecovery(t *testing.T) {
	source, oracle := abandonFixtureJournal(t, "hot")
	if rows, err := nativeFixtureLedger(oracle); len(rows) != 0 || !errors.Is(err, sqlite3.READONLY_ROLLBACK) {
		t.Fatalf("native read-only SQLite must require recovery: rows=%+v err=%v", rows, err)
	}
	// Only the detached synthetic copy may be opened for recovery.
	createFixture(t, oracle, "SELECT count(*) FROM model_usage;")
	if rows, err := nativeFixtureLedger(oracle); err != nil || !slices.Equal(rows, mainFixtureLedger) {
		t.Fatalf("native rollback did not restore A/C and all four buckets: rows=%+v err=%v", rows, err)
	}
	dir := filepath.Dir(source)
	before := fixtureState(t, dir)
	if got, err := readFixture(t, source, MaxRoundEvents, MaxRoundBytes); len(got.Events) != 0 || !errors.Is(err, sqliteengine.ErrHotJournal) {
		t.Fatalf("adapter accepted a hot source without recovery: events=%+v err=%v", got.Events, err)
	}
	if len(before) != 2 || !reflect.DeepEqual(before, fixtureState(t, dir)) {
		t.Fatal("adapter modified a hot source member or created a sidecar")
	}
}

func requireZCodeFixtureDB(t *testing.T, path, subdir string) {
	t.Helper()
	parent := testutil.GoFixtureParent(testutil.CheckoutRoot(t))
	rel, err := filepath.Rel(parent, path)
	parts := strings.Split(rel, string(filepath.Separator))
	if err != nil || !filepath.IsLocal(rel) || len(parts) != 3 ||
		!strings.HasPrefix(parts[0], "ts-go-") || parts[1] != subdir || parts[2] != "db.sqlite" {
		t.Fatalf("not a synthetic test database: %s", path)
	}
	if resolved, err := filepath.EvalSymlinks(path); err != nil || !strings.EqualFold(resolved, path) {
		t.Fatalf("synthetic test database is missing or redirected: %s, %v", resolved, err)
	}
}

const abandonedWALExitCode = 24

// Two writes to spilled pages in one transaction can invalidate the first
// cumulative frame checksum even though the header's salts still match.
func TestWriteOverwrittenZCodeWAL(t *testing.T) {
	args := os.Args
	if len(args) != 6 || args[2] != "--" || args[3] != "zcode-overwrite-wal" {
		return
	}
	path, exit := args[4], args[5]
	requireZCodeFixtureDB(t, path, "writer")
	conn, err := sqlite3.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	switch exit {
	case "normal_no_ckpt":
		if _, err := conn.Config(sqlite3.DBCONFIG_NO_CKPT_ON_CLOSE, true); err != nil {
			t.Fatal(err)
		}
	case "abrupt_default":
	default:
		t.Fatalf("unknown WAL writer exit mode: %q", exit)
	}
	if err := conn.Exec(`
		WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<4)
		INSERT INTO message SELECT printf('seed-%d',i),zeroblob(3500) FROM n;
		PRAGMA journal_mode=WAL;
		PRAGMA wal_autocheckpoint=0;
		PRAGMA wal_checkpoint(TRUNCATE);
		PRAGMA cache_size=5;
		BEGIN;
		UPDATE message SET data=replace(printf('%03500d',0),'0','a');
		UPDATE message SET data=replace(printf('%03500d',0),'0','b');
		ROLLBACK;
	`); err != nil {
		t.Fatal(err)
	}
	if exit == "abrupt_default" {
		os.Exit(abandonedWALExitCode)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestLedgerReadsCheckedMainWithOverwrittenFirstWALFrame(t *testing.T) {
	for _, mode := range []string{"abrupt_default", "normal_no_ckpt"} {
		t.Run(mode, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			writerDir, sourceDir := filepath.Join(root, "writer"), filepath.Join(root, "source")
			for _, dir := range []string{writerDir, sourceDir} {
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatal(err)
				}
			}
			writer := filepath.Join(writerDir, "db.sqlite")
			createFixture(t, writer, fixtureDDL(t))
			child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestWriteOverwrittenZCodeWAL$", "--", "zcode-overwrite-wal", writer, mode)
			out, err := child.CombinedOutput()
			if mode == "abrupt_default" {
				if e, ok := err.(*exec.ExitError); !ok || e.ExitCode() != abandonedWALExitCode {
					t.Fatalf("writer did not reach abrupt exit: %v, %s", err, out)
				}
			} else if err != nil {
				t.Fatalf("writer did not close normally: %v, %s", err, out)
			}
			checkRolledBackWAL(t, writer+"-wal", true)
			source, oracle := filepath.Join(sourceDir, "db.sqlite"), filepath.Join(root, "oracle.sqlite")
			copyLedgerFixture(t, writer, source, "", "-wal")
			copyLedgerFixture(t, writer, oracle, "", "-wal")
			checkFixtureLedgerAgainstSQLite(t, source, oracle, mainFixtureLedger)
		})
	}
}
