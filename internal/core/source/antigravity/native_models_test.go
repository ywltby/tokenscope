package antigravity

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/ext/fts5"
	"github.com/ywltby/tokenscope/internal/testutil"
)

const nativeFixtureStepTable = "CREATE TABLE steps (idx INTEGER, step_type INTEGER, metadata BLOB)"
const nativeFixtureGenerationTable = "CREATE TABLE gen_metadata (idx INTEGER, data BLOB)"

func nativeFixtureDatabase(t *testing.T, profile, session, schema string) (string, *sqlite3.Conn) {
	t.Helper()
	dir := filepath.Join(profile, "conversations")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, session+".db")
	db, err := sqlite3.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if schema != "" {
		nativeFixtureExec(t, db, schema)
	}
	return path, db
}

func nativeFixtureExec(t *testing.T, db *sqlite3.Conn, sql string) {
	t.Helper()
	if err := db.Exec(sql); err != nil {
		t.Fatalf("fixture SQL %q: %v", sql, err)
	}
}

func nativeFixturePut(t *testing.T, db *sqlite3.Conn, query string, index int64, value any) {
	t.Helper()
	stmt, tail, err := db.Prepare(query)
	if err != nil || tail != "" {
		t.Fatalf("prepare fixture %q: %v, %q", query, err, tail)
	}
	defer stmt.Close()
	if err := stmt.BindInt64(1, index); err != nil {
		t.Fatal(err)
	}
	switch v := value.(type) {
	case []byte:
		err = stmt.BindBlob(2, v)
	case string:
		err = stmt.BindText(2, v)
	default:
		t.Fatalf("unexpected fixture value %T", v)
	}
	if err != nil {
		t.Fatal(err)
	}
	if stmt.Step() || stmt.Err() != nil {
		t.Fatalf("execute fixture %q: %v", query, stmt.Err())
	}
}

func nativeFixtureClose(t *testing.T, db *sqlite3.Conn) {
	t.Helper()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func nativeFixtureWire(field uint64, value []byte) []byte {
	wire := binary.AppendUvarint(nil, field<<3|2)
	wire = binary.AppendUvarint(wire, uint64(len(value)))
	return append(wire, value...)
}

func nativeFixtureIndex(index uint64) []byte {
	if index == 0 {
		return nativeFixtureWire(20, nil)
	}
	return nativeFixtureWire(20, binary.AppendUvarint([]byte{0x18}, index))
}

func nativeFixtureModel(base string, tiered ...[]byte) []byte {
	response := nativeFixtureWire(19, []byte(base))
	for _, t := range tiered {
		response = append(response, t...)
	}
	return nativeFixtureWire(1, response)
}

func nativeFixturePutStep(t *testing.T, db *sqlite3.Conn, step int64, data any) {
	t.Helper()
	nativeFixturePut(t, db, "INSERT INTO steps VALUES(?1,15,?2)", step, data)
}

func nativeFixturePutGeneration(t *testing.T, db *sqlite3.Conn, index int64, data any) {
	t.Helper()
	nativeFixturePut(t, db, "INSERT INTO gen_metadata VALUES(?1,?2)", index, data)
}

func TestNativeExactStepProjection(t *testing.T) {
	profile := testutil.RecycledTempDir(t)
	const session = "exact.with.dot"
	_, db := nativeFixtureDatabase(t, profile, session, nativeFixtureStepTable+";"+nativeFixtureGenerationTable)
	for _, pair := range [][2]uint64{
		{1, 7}, {2, 0}, {3, 3}, {4, 4}, {5, 5}, {7, 7}, {7, 5}, {8, 8}, {9, 99},
		{10, math.MaxUint64}, {11, 11}, {12, 12}, {13, 13}, {14, 14}, {15, 15}, {17, 17},
		{18, 18}, {19, 19}, {21, 21}, {24, 24},
	} {
		nativeFixturePutStep(t, db, int64(pair[0]), nativeFixtureIndex(pair[1]))
	}
	nativeFixturePut(t, db, "INSERT INTO steps VALUES(?1,16,?2)", 6, nativeFixtureIndex(5))
	nativeFixturePutStep(t, db, 16, bytes.Repeat([]byte{0x80}, 12))
	nativeFixturePutStep(t, db, 20, string(nativeFixtureIndex(0))) // TEXT must not be coerced to BLOB.
	// A matched unknown tagged group is skipped. A mismatched one invalidates
	// the step even when a generation reference is otherwise present.
	nativeFixturePutStep(t, db, 22, append([]byte{0x13, 0x08, 1, 0x14}, nativeFixtureIndex(22)...))
	nativeFixturePutStep(t, db, 23, append([]byte{0x13, 0x08, 1, 0x1c}, nativeFixtureIndex(22)...))
	for _, row := range []struct {
		idx  int64
		blob []byte
	}{
		{0, nativeFixtureModel("base-zero")},
		{7, nativeFixtureModel("base-seven", nativeFixtureWire(21, []byte("Gemini 3.8 Flash (High)")))},
		{3, nativeFixtureModel("base-three", []byte{0xa8, 1, 7})},
		{4, nativeFixtureModel("base-four", nativeFixtureWire(21, []byte{0xff}))},
		{5, nativeFixtureModel("base-five", nativeFixtureWire(21, []byte("Orchestrator (Neon)")))},
		{8, nativeFixtureModel("dupe-a")}, {8, nativeFixtureModel("dupe-a")},
		{11, nativeFixtureModel("gemini-flash-worker-agy", nativeFixtureWire(21, []byte("Gemini Flash")))},
		{12, nativeFixtureModel("base-twelve", nativeFixtureWire(21, []byte("project-worker-experimental")))},
		{13, nativeFixtureModel(" UNKNOWN ", nativeFixtureWire(21, []byte(" ")))},
		{14, nativeFixtureModel("Arbitrary.Model:v1")},
		{15, []byte{0x0a, 0x09, 0x80}},
		{17, nativeFixtureModel("not-a-candidate")},
		{18, nativeFixtureModel("fallback-base", nativeFixtureWire(21, []byte("a")), nativeFixtureWire(21, []byte("b")))},
		{19, nativeFixtureModel("unused", nativeFixtureWire(21, []byte("repeated")), nativeFixtureWire(21, []byte("repeated")))},
		{22, nativeFixtureModel("one", nativeFixtureWire(21, []byte("provider/---")))},
		{24, nativeFixtureModel("provider/_._", nativeFixtureWire(21, []byte(strings.Repeat("界", 171))))},
	} {
		nativeFixturePutGeneration(t, db, row.idx, row.blob)
	}
	nativeFixturePutGeneration(t, db, 21, string(nativeFixtureModel("typed-blob-only")))
	nativeFixtureClose(t, db)
	steps := []uint64{math.MaxUint64, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 18, 19, 20, 21, 22, 23, 24}
	result := loadNative(profile, session, steps, nil)
	want := map[uint64]string{
		1: "gemini-3.8-flash-high", 2: "base-zero", 3: "base-three",
		4: "base-four", 5: "base-five", 12: "project-worker-experimental",
		14: "Arbitrary.Model:v1", 18: "fallback-base", 19: "repeated", 22: "one",
	}
	if result.State != NativeLoaded || result.AuthorizedRoot != profile || !reflect.DeepEqual(result.Models(), want) {
		t.Fatalf("native projection = %+v; models=%v want %v", result, result.Models(), want)
	}
	if result.Revision != "573f3ea66682d595aa46ee8498319198d345d4a7041aaa131ede5ce5108a54ab" {
		t.Fatalf("native revision = %s", result.Revision)
	}
	result.Models()[1] = "mutated"
	hit := loadNative(profile, session, steps, nil)
	if model, ok := hit.Model(1); !ok || model != want[1] || hit.Revision != result.Revision || hit.Stats.Attempted != 1 || hit.Stats.BytesRead == 0 {
		t.Fatalf("cache hit let a change escape or skipped capture: model=%q, present=%t, projection=%+v", model, ok, hit)
	}
	if _, ok := hit.Model(17); ok {
		t.Fatal("an unrequested step was projected")
	}
}

type nativeFixtureMember struct {
	name     string
	length   int64
	mtime    time.Time
	checksum [32]byte
}

func nativeFixtureFingerprint(t *testing.T, dir string) []nativeFixtureMember {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	directory, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := []nativeFixtureMember{{name: ".", length: directory.Size(), mtime: directory.ModTime()}}
	for _, entry := range entries {
		member, err := entry.Info()
		if err != nil || !member.Mode().IsRegular() {
			t.Fatalf("fixture member %s: %v, %v", entry.Name(), member, err)
		}
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, nativeFixtureMember{entry.Name(), member.Size(), member.ModTime(), sha256.Sum256(raw)})
	}
	return out
}

func TestNativeWALWithoutShmAndBusyIsOneAttempt(t *testing.T) {
	temp := testutil.RecycledTempDir(t)
	const session = "synthetic"
	profile := filepath.Join(temp, "writer")
	dbPath, writer := nativeFixtureDatabase(t, profile, session, nativeFixtureStepTable+";"+nativeFixtureGenerationTable)
	nativeFixturePutStep(t, writer, 1, nativeFixtureIndex(0))
	nativeFixturePutGeneration(t, writer, 0, nativeFixtureModel("checkpointed"))
	nativeFixtureExec(t, writer, "PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; PRAGMA wal_checkpoint(TRUNCATE)")
	original, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	nativeFixturePut(t, writer, "UPDATE gen_metadata SET data=?2 WHERE idx=?1", 0, nativeFixtureModel("wal-only-model"))
	wal, err := os.ReadFile(dbPath + "-wal")
	if err != nil || len(wal) <= 32 {
		t.Fatalf("synthetic WAL length=%d, err=%v", len(wal), err)
	}
	live := loadNative(profile, session, []uint64{1}, nil)
	if live.State != NativeLoaded || live.Models()[1] != "wal-only-model" {
		t.Fatalf("live WAL native snapshot should read committed model: %+v", live)
	}
	nativeFixtureClose(t, writer)

	// Bare non-WAL write handle (no -wal/-shm) remains one non-retryable attempt.
	bare, err := os.OpenFile(dbPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	busy := loadNative(profile, session, []uint64{1}, nil)
	if err := bare.Close(); err != nil {
		t.Fatal(err)
	}
	if busy.State != NativeUnusable || busy.Stats.Attempted != 1 || busy.Stats.Opened != 0 ||
		busy.Stats.BytesRead != 0 || len(busy.Models()) != 0 {
		t.Fatalf("bare busy native snapshot should not retry or read payload: %+v", busy)
	}

	profile = filepath.Join(temp, "source")
	dir := filepath.Join(profile, "conversations")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	dbPath = filepath.Join(dir, session+".db")
	if err := os.WriteFile(dbPath, original, 0o600); err != nil {
		t.Fatal(err)
	}
	steps := []uint64{1}
	if old := loadNative(profile, session, steps, nil); old.State != NativeLoaded || old.Models()[1] != "checkpointed" {
		t.Fatalf("fixture main-only witness should lack the committed WAL update: %+v", old)
	}
	if err := os.WriteFile(dbPath+"-wal", wal, 0o600); err != nil {
		t.Fatal(err)
	}
	before := nativeFixtureFingerprint(t, dir)
	for trial := 0; trial < 2; trial++ {
		loaded := loadNative(profile, session, steps, nil)
		if loaded.State != NativeLoaded || loaded.Models()[1] != "wal-only-model" || loaded.Stats.Attempted != 1 ||
			loaded.Stats.Opened != 1 || loaded.Stats.BytesRead != int64(len(original)+len(wal)) ||
			loaded.Stats.PeakBytes < loaded.Stats.BytesRead {
			t.Fatalf("WAL read trial %d: %+v, model=%v", trial, loaded, loaded.Models())
		}
		if after := nativeFixtureFingerprint(t, dir); !reflect.DeepEqual(before, after) {
			t.Fatalf("snapshot changed source directory before=%+v after=%+v", before, after)
		}
	}
	if _, err := os.Lstat(dbPath + "-shm"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("snapshot created SHM: %v", err)
	}
}

func TestNativeMissingOversizeAndNoCandidates(t *testing.T) {
	profile := testutil.RecycledTempDir(t)
	dir := filepath.Join(profile, "conversations")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := loadNative(profile, "absent", nil, nil); got.State != NativeNoCandidates || got.AuthorizedRoot != "" ||
		got.Stats.Attempted != 0 || got.Revision != "e1ff188da33fbfe37e397ad8fcb7361b7363c9ac2403ad5517e11f3d7f325961" {
		t.Fatalf("no candidates = %+v", got)
	}
	if got := loadNative(profile, "absent", []uint64{1}, nil); got.State != NativeMissing || got.AuthorizedRoot != profile ||
		got.Stats.Attempted != 1 || got.Stats.Opened != 0 || got.Stats.BytesRead != 0 {
		t.Fatalf("missing = %+v", got)
	}
	if got := loadNative(profile, "../escape", []uint64{1}, nil); got.State != NativeNoAuthorizedRoot ||
		got.AuthorizedRoot != "" || got.Stats.Attempted != 0 {
		t.Fatalf("invalid session path was accepted: %+v", got)
	}
	path := filepath.Join(dir, "oversize.db")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(f.Truncate(64*1024*1024+1), f.Close()); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := loadNative(profile, "oversize", []uint64{1}, nil); got.State != NativeUnusable ||
		got.Stats.Attempted != 1 || got.Stats.Opened != 1 || got.Stats.BytesRead != 0 {
		t.Fatalf("over limit should not read payload: %+v", got)
	}
	after, err := os.Stat(path)
	if err != nil || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		t.Fatalf("oversize snapshot changed source: before=%v after=%v err=%v", before, after, err)
	}
}

func TestNativeRevisionIsEffectiveOnlyAndRejectsViews(t *testing.T) {
	profile := testutil.RecycledTempDir(t)
	const session = "revision"
	path, db := nativeFixtureDatabase(t, profile, session, nativeFixtureStepTable+";"+nativeFixtureGenerationTable)
	nativeFixturePutStep(t, db, 1, nativeFixtureIndex(0))
	nativeFixturePutGeneration(t, db, 0, nativeFixtureModel("current"))
	nativeFixtureClose(t, db)
	pick := func() NativeProjection { return loadNative(profile, session, []uint64{1}, nil) }
	good := pick()
	if good.State != NativeLoaded {
		t.Fatalf("initial native = %+v", good)
	}
	db, err := sqlite3.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	nativeFixturePutStep(t, db, 999, nativeFixtureIndex(999))
	nativeFixturePutGeneration(t, db, 999, nativeFixtureModel("off-scope"))
	nativeFixtureClose(t, db)
	if changed := pick(); changed.Revision != good.Revision {
		t.Fatalf("off-scope metadata changed revision from %s to %s", good.Revision, changed.Revision)
	}
	db, err = sqlite3.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	nativeFixtureExec(t, db, "ALTER TABLE gen_metadata RENAME TO backing; CREATE VIEW gen_metadata AS SELECT idx,data FROM backing")
	nativeFixtureClose(t, db)
	for _, steps := range [][]uint64{{1}, {2}, {math.MaxUint64}} {
		if blocked := loadNative(profile, session, steps, nil); blocked.State != NativeUnusable ||
			len(blocked.Models()) != 0 || blocked.Revision == good.Revision {
			t.Fatalf("view should fail both upfront prepares with steps %v: %+v", steps, blocked)
		}
	}
}

func TestNativeSameNameVirtualTablesRejectBothQueries(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("frozen Windows source and Recycle Bin")
	}
	const switchEnv = "TOKENSCOPE_TEST_NATIVE_VTAB_CHILD"
	which := os.Getenv(switchEnv)
	if which == "" {
		for _, table := range []string{"steps", "gen_metadata"} {
			t.Run(table, func(t *testing.T) {
				cmd := exec.Command(os.Args[0], "-test.run=^TestNativeSameNameVirtualTablesRejectBothQueries$", "-test.v")
				cmd.Env = append(os.Environ(), switchEnv+"="+table)
				out, err := cmd.CombinedOutput()
				if err != nil || !strings.Contains(string(out), "same connection verified "+table) {
					t.Fatalf("virtual table control child %s: %v\n%s", table, err, out)
				}
				t.Log(strings.TrimSpace(string(out)))
			})
		}
		return
	}
	profile := testutil.RecycledTempDir(t)
	const session = "virtual"
	_, db := nativeFixtureDatabase(t, profile, session, "")
	if err := fts5.Register(db); err != nil {
		t.Fatal(err)
	}
	switch which {
	case "steps":
		nativeFixtureExec(t, db, "CREATE VIRTUAL TABLE steps USING fts5(idx UNINDEXED, step_type UNINDEXED, metadata UNINDEXED); "+nativeFixtureGenerationTable)
	case "gen_metadata":
		nativeFixtureExec(t, db, nativeFixtureStepTable+"; CREATE VIRTUAL TABLE gen_metadata USING fts5(idx UNINDEXED,data UNINDEXED)")
	default:
		t.Fatalf("unexpected virtual table witness %s", which)
	}
	nativeFixturePutStep(t, db, 1, nativeFixtureIndex(0))
	nativeFixturePutGeneration(t, db, 0, nativeFixtureModel("real-control"))
	nativeFixtureClose(t, db)

	query, witness, id := "SELECT metadata FROM steps WHERE idx=?1 AND step_type=15", nativeFixtureIndex(0), int64(1)
	if which == "gen_metadata" {
		query, witness, id = "SELECT data FROM gen_metadata WHERE idx=?1", nativeFixtureModel("real-control"), 0
	}
	var controls int
	// The process-local registry has no reset. Register only after writing
	// the fixture and only in this isolated test subprocess.
	sqlite3.AutoExtension(func(conn *sqlite3.Conn) error {
		for _, config := range []sqlite3.DBConfig{sqlite3.DBCONFIG_TRUSTED_SCHEMA, sqlite3.DBCONFIG_ENABLE_VIEW} {
			if on, err := conn.Config(config, false); err != nil || on {
				return fmt.Errorf("configure positive control: on=%t %w", on, err)
			}
		}
		if err := fts5.Register(conn); err != nil {
			return err
		}
		control, tail, err := conn.Prepare(query)
		if err != nil {
			return fmt.Errorf("unrestricted positive control: %w", err)
		}
		defer control.Close()
		if tail != "" {
			return errors.New("unrestricted control produced a trailing statement")
		}
		if err := control.BindInt64(1, id); err != nil {
			return err
		}
		if !control.Step() || !bytes.Equal(control.ColumnRawBlob(0), witness) {
			return fmt.Errorf("unrestricted positive control did not see its fixture: %v", control.Err())
		}
		restricted, _, err := conn.PrepareFlags(query, sqlite3.PREPARE_NO_VTAB)
		if restricted != nil {
			_ = restricted.Close()
		}
		if err == nil || !strings.Contains(err.Error(), "no such table") || strings.Contains(err.Error(), "no such module") {
			return fmt.Errorf("PREPARE_NO_VTAB restriction did not reject a working virtual table: %v", err)
		}
		controls++
		t.Logf("same connection verified %s", which)
		return nil
	})
	// For the second query, node 99 has no preceding matching step.
	// The virtual table must still be rejected by preparing both queries.
	candidates := []uint64{1}
	if which == "gen_metadata" {
		candidates = []uint64{99}
	}
	if got := loadNative(profile, session, candidates, nil); got.State != NativeUnusable || len(got.Models()) != 0 || controls != 1 {
		t.Fatalf("virtual table capture = %+v, positive controls=%d", got, controls)
	}
}
