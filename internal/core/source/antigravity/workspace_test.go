package antigravity

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/ext/fts5"
	"github.com/ywltby/tokenscope/internal/core/fsutil"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

const workspaceFixtureName = "conversation_summaries.db"

func TestWorkspaceStrictTwoColumnProjection(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	db := openWorkspaceFixture(t, root)
	workspaceExec(t, db, `
CREATE TABLE conversation_summaries(conversation_id, workspace_uris);
INSERT INTO conversation_summaries VALUES
 ('session','[null,4,{}, "https://example.invalid", "/not-a-uri","file:///C:/broken/../path","FiLe:///c:/test/%E5%B7%A5%E4%BD%9C","file:///C:/later"]'),
 ('case','["file:///C:/lower"]'),
 ('CASE','["file:///C:/upper"]'),
 (' ','["file:///space-id"]'),
 ('conflict','["file:///alpha"]'),
 ('conflict','["file:///beta"]'),
 ('conflict','["file:///beta"]'),
 ('same','["file:///c:/same"]'),
 ('same','["FILE:///C:/same"]'),
 ('malformed','["file:///valid",]'),
 ('bad-later-value','["file:///valid",1e999]'),
 ('bad-escape','["file:///valid","\uD800"]'),
 ('no-uri','[null,"relative", "/absolute", "https://example.invalid"]'),
 ('not-array','{"v":"file:///valid"}'),
 ('empty-array','[]'),
 ('empty-sql',NULL),
 ('', '["file:///empty-id"]'),
 (42,'["file:///not-typed-text"]'),
 (x'78','["file:///blob-id"]'),
 (CAST(x'ff' AS TEXT),'["file:///invalid-text-id"]'),
 ('blob-uri',x'5b225c2f6f6b225d'),
 ('invalid-uri-text',CAST(x'ff' AS TEXT));
`)
	workspaceClose(t, db)
	before := workspaceDiskState(t, root)
	m := LoadWorkspace(root, "")
	if m.State() != WorkspaceLoaded || m.Diagnostic() != "" {
		t.Fatalf("two-column mapping unavailable: %v %q", m.State(), m.Diagnostic())
	}
	for id, want := range map[string]string{"session": "C:/test/工作", "case": "C:/lower", "CASE": "C:/upper", " ": "/space-id", "same": "C:/same"} {
		assertWorkspaceProject(t, m, id, want)
	}
	for _, id := range []string{"conflict", "malformed", "bad-later-value", "bad-escape", "no-uri", "not-array", "empty-array", "empty-sql", "", "42", "x", "\xff", "blob-uri", "invalid-uri-text"} {
		if got, ok := m.Project(id); ok || got != "" {
			t.Errorf("invalid workspace row %q leaked %q (%t)", id, got, ok)
		}
	}
	assertWorkspaceTreeUnchanged(t, root, before)
}

func TestWorkspaceRevisionAndCaptureCacheTrackDifferentInputs(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	if got := LoadWorkspace(root, ""); got.State() != WorkspaceMissing || got.Diagnostic() != "" || got.Revision() != "1bfc398d69dbf589b45c5ca18c1800804bb3b2972179d7845caeeb211306d77a" {
		t.Fatalf("initial workspace should be Missing: %v %q %q", got.State(), got.Revision(), got.Diagnostic())
	}
	db := openWorkspaceFixture(t, root)
	workspaceExec(t, db, `CREATE TABLE conversation_summaries(conversation_id, workspace_uris, label);
INSERT INTO conversation_summaries VALUES('session','["file:///C:/test/%E5%B7%A5%E4%BD%9C"]','one')`)
	workspaceClose(t, db)
	file := filepath.Join(root, workspaceFixtureName)
	when := time.Unix(1690000000, 0)
	if err := os.Chtimes(file, when, when); err != nil {
		t.Fatal(err)
	}
	before := workspaceDiskState(t, root)
	a := LoadWorkspace(root, "")
	if a.Revision() != "0596ec78efe9bd7a42d4b6ad85699dcf9bd718ddfac0fe1b599140bab19c5c48" || a != LoadWorkspace(root, "") {
		t.Fatalf("projection revision/cache miss: %q", a.Revision())
	}
	assertWorkspaceProject(t, a, "session", "C:/test/工作")
	assertWorkspaceTreeUnchanged(t, root, before)
	edit := func(sql string) {
		db := openWorkspaceFixture(t, root)
		workspaceExec(t, db, sql)
		workspaceClose(t, db)
		if err := os.Chtimes(file, when, when); err != nil {
			t.Fatal(err)
		}
	}
	edit("UPDATE conversation_summaries SET label='two'")
	unrelated := LoadWorkspace(root, "")
	if a == unrelated || a.Revision() != unrelated.Revision() {
		t.Fatalf("unprojected source change must miss raw cache but keep projection revision: %q -> %q", a.Revision(), unrelated.Revision())
	}
	edit(`UPDATE conversation_summaries SET workspace_uris='["file:///C:/test/%E6%B5%8B%E8%AF%95"]'`)
	changed := LoadWorkspace(root, "")
	if unrelated == changed || unrelated.Revision() == changed.Revision() {
		t.Fatalf("project edit failed to change digest/revision: %q", changed.Revision())
	}
	disk := workspaceDiskState(t, root)
	if before[1].Name != disk[1].Name || before[1].Size != disk[1].Size || !before[1].MTime.Equal(disk[1].MTime) || before[1].Hash == disk[1].Hash {
		t.Fatalf("fixture must have same size/mtime with actual new contents: before=%+v after=%+v", before, disk)
	}
	assertWorkspaceProject(t, changed, "session", "C:/test/测试")
	assertWorkspaceProject(t, a, "session", "C:/test/工作")
}

func TestWorkspaceReadsCommittedWALWithoutSHMOrSourceWrites(t *testing.T) {
	fixture := testutil.RecycledTempDir(t)
	writerRoot := filepath.Join(fixture, "writer")
	readRoot := filepath.Join(fixture, "source")
	for _, root := range []string{writerRoot, readRoot} {
		if err := os.Mkdir(root, 0700); err != nil {
			t.Fatal(err)
		}
	}
	db := openWorkspaceFixture(t, writerRoot)
	workspaceExec(t, db, `PRAGMA page_size=512;
CREATE TABLE conversation_summaries(conversation_id, workspace_uris);
INSERT INTO conversation_summaries VALUES('session','["file:///old"]');
PRAGMA journal_mode=wal;
PRAGMA wal_autocheckpoint=0;
PRAGMA wal_checkpoint(TRUNCATE);
UPDATE conversation_summaries SET workspace_uris='["file:///latest"]'`)
	writerPath := filepath.Join(writerRoot, workspaceFixtureName)
	readPath := filepath.Join(readRoot, workspaceFixtureName)
	for _, suffix := range []string{"", "-wal"} {
		raw, err := os.ReadFile(writerPath + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if suffix == "-wal" && len(raw) <= 32 {
			t.Fatalf("fixture lost committed WAL frames: %d bytes", len(raw))
		}
		if err := os.WriteFile(readPath+suffix, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	workspaceClose(t, db)
	raw, err := os.ReadFile(readPath)
	if err != nil {
		t.Fatal(err)
	}
	mainOnly, err := sqliteengine.OpenSnapshotReadOnly(raw)
	if err != nil {
		t.Fatal(err)
	}
	got, err := mainOnly.QueryString("SELECT workspace_uris FROM conversation_summaries")
	if closeErr := mainOnly.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != nil || got != `["file:///old"]` {
		t.Fatalf("main-only control = %q %v", got, err)
	}
	before := workspaceDiskState(t, readRoot)
	if len(before) != 3 || before[2].Name != workspaceFixtureName+"-wal" {
		t.Fatalf("source fixture should have main + WAL only: %+v", before)
	}
	assertWorkspaceProject(t, LoadWorkspace(readRoot, ""), "session", "/latest")
	assertWorkspaceTreeUnchanged(t, readRoot, before)
}

func TestWorkspaceRetryReleasesMainHandleBeforeBackoff(t *testing.T) {
	for _, member := range []string{"-wal", "-journal"} {
		t.Run(member, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			path := simpleWorkspaceFixture(t, root)
			sidecar := path + member
			if err := os.WriteFile(sidecar, nil, 0600); err != nil {
				t.Fatal(err)
			}
			before := workspaceDiskState(t, root)
			lock, err := os.OpenFile(sidecar, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			var tries int
			var delays []time.Duration
			m := loadWorkspaceWith(func() (*WorkspaceMapping, error) {
				tries++
				return loadWorkspaceOnce(root)
			}, func(d time.Duration) {
				delays = append(delays, d)
				mainWriter, err := os.OpenFile(path, os.O_RDWR, 0)
				if err != nil {
					t.Fatalf("failed capture retained the main read lock during retry: %v", err)
				}
				if err := mainWriter.Close(); err != nil {
					t.Fatal(err)
				}
				if err := lock.Close(); err != nil {
					t.Fatal(err)
				}
			})
			if tries != 2 || !reflect.DeepEqual(delays, []time.Duration{50 * time.Millisecond}) {
				t.Fatalf("sharing recovery tries and delays = %d %v", tries, delays)
			}
			assertWorkspaceProject(t, m, "session", "/latest")
			assertWorkspaceTreeUnchanged(t, root, before)
		})
	}
}

func TestWorkspaceRetriesTwiceThenRecoversWithoutCachingFailure(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	path := simpleWorkspaceFixture(t, root)
	before := workspaceDiskState(t, root)
	lock, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	tries := 0
	var delays []time.Duration
	m := loadWorkspaceWith(func() (*WorkspaceMapping, error) {
		tries++
		return loadWorkspaceOnce(root)
	}, func(d time.Duration) { delays = append(delays, d) })
	const occupied = "Antigravity CLI 工作区索引正被写入占用，本次未能更新项目归属，用量已统计"
	if tries != 3 || !reflect.DeepEqual(delays, []time.Duration{50 * time.Millisecond, 150 * time.Millisecond}) || m.State() != WorkspaceUnusable || m.Diagnostic() != occupied {
		t.Fatalf("exhaustion tries=%d delays=%v state=%v reason=%q", tries, delays, m.State(), m.Diagnostic())
	}
	now := time.Now()
	m = LoadWorkspace(root, "")
	if time.Since(now) < 200*time.Millisecond || m.State() != WorkspaceUnusable || m.Diagnostic() != occupied {
		t.Fatalf("real production retry budget exhausted early or misclassified: elapsed=%v state=%v reason=%q", time.Since(now), m.State(), m.Diagnostic())
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	assertWorkspaceProject(t, LoadWorkspace(root, ""), "session", "/latest")
	assertWorkspaceTreeUnchanged(t, root, before)
}

func TestWorkspaceRejectedInputsNeverRetry(t *testing.T) {
	base := testutil.RecycledTempDir(t)
	outside, isolated := filepath.Join(base, "outside"), filepath.Join(base, "inside")
	for _, path := range []string{outside, isolated} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	path := simpleWorkspaceFixture(t, outside)
	before := workspaceDiskState(t, outside)
	blocked := LoadWorkspace(outside, isolated)
	if blocked.State() != WorkspaceBlocked || !blocked.SourceReadsBlocked() || blocked.Revision() != "ba3d98c1f9ac4d68735913755d6eff31a54ec0883256b5e918054c3e34a1881f" || strings.Contains(blocked.Diagnostic(), outside) {
		t.Fatalf("out-of-scope fixture not safely blocked: %v %q %q", blocked.State(), blocked.Revision(), blocked.Diagnostic())
	}
	if missing := LoadWorkspace(filepath.Join(isolated, "missing", "profile"), isolated); missing.State() != WorkspaceMissing || missing.SourceReadsBlocked() || missing.Diagnostic() != "" {
		t.Errorf("missing descendant is not an acceptance violation: %v %q", missing.State(), missing.Diagnostic())
	}
	assertWorkspaceTreeUnchanged(t, outside, before)
	check := func(path string, state WorkspaceState, part string) {
		t.Helper()
		tries := 0
		m := loadWorkspaceWith(func() (*WorkspaceMapping, error) {
			tries++
			return loadWorkspaceOnce(path)
		}, func(time.Duration) { t.Fatal("non-sharing failure triggered retry") })
		if tries != 1 || m.State() != state || !strings.Contains(m.Diagnostic(), part) {
			t.Fatalf("attempts=%d state=%v diagnostic=%q", tries, m.State(), m.Diagnostic())
		}
	}
	check(isolated, WorkspaceMissing, "")
	for _, suffix := range []string{"-journal", "-wal"} {
		if err := os.WriteFile(path+suffix, []byte("not a clean sidecar"), 0600); err != nil {
			t.Fatal(err)
		}
		check(outside, WorkspaceUnusable, "未清理的回滚日志")
	}
	if err := os.WriteFile(path+"-journal", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+"-wal", make([]byte, 32), 0600); err != nil {
		t.Fatal(err)
	}
	check(outside, WorkspaceUnusable, "WAL 格式或校验和无效")
	if err := os.Link(path, filepath.Join(isolated, "same-inode")); err != nil {
		t.Fatal(err)
	}
	check(outside, WorkspaceUnusable, "不是独立常规文件")
}

func TestWorkspaceRejectsViewAndVirtualTableOnActualSnapshot(t *testing.T) {
	const child = "TOKENSCOPE_TEST_WORKSPACE_VTAB_CHILD"
	if os.Getenv(child) != "1" {
		self, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(self, "-test.run=^"+t.Name()+"$", "-test.v")
		cmd.Env = append(os.Environ(), child+"=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("workspace VTAB proof subprocess: %v\n%s", err, out)
		}
		t.Logf("%s", out)
		return
	}
	root := testutil.RecycledTempDir(t)
	db := openWorkspaceFixture(t, root)
	workspaceExec(t, db, "CREATE TABLE real_values (conversation_id, workspace_uris); CREATE VIEW conversation_summaries AS SELECT conversation_id, workspace_uris FROM real_values")
	workspaceClose(t, db)
	m := LoadWorkspace(root, "")
	if m.State() != WorkspaceUnusable || m.Diagnostic() != "Antigravity CLI 工作区索引的 SQLite 内容不可用" {
		t.Fatalf("view did not get denied: %v %q", m.State(), m.Diagnostic())
	}
	db = openWorkspaceFixture(t, root)
	if err := fts5.Register(db); err != nil {
		t.Fatalf("fixture-only FTS5: %v", err)
	}
	workspaceExec(t, db, `DROP VIEW conversation_summaries;
CREATE VIRTUAL TABLE conversation_summaries USING fts5(conversation_id, workspace_uris);
INSERT INTO conversation_summaries VALUES('planted', '["file:///virtual-positive"]')`)
	workspaceClose(t, db)
	positive := 0
	// This process opens only the fixture snapshot after registering the
	// test-only callback. Prove the same connection can read the stored row
	// without NO_VTAB before the real workspace query uses restricted prepare.
	sqlite3.AutoExtension(func(conn *sqlite3.Conn) error {
		if err := fts5.Register(conn); err != nil {
			return err
		}
		stmt, _, err := conn.Prepare("SELECT conversation_id, workspace_uris FROM conversation_summaries")
		if err != nil {
			return fmt.Errorf("unrestricted positive witness: %w", err)
		}
		defer stmt.Close()
		if !stmt.Step() || stmt.ColumnText(0) != "planted" || stmt.ColumnText(1) != `["file:///virtual-positive"]` {
			return fmt.Errorf("could not read planted same-connection virtual table: %v", stmt.Err())
		}
		positive++
		return nil
	})
	m = LoadWorkspace(root, "")
	if positive != 1 || m.State() != WorkspaceUnusable || m.Diagnostic() != "Antigravity CLI 工作区索引的 SQLite 内容不可用" {
		t.Fatalf("view/NO_VTAB negative control: unrestricted positives=%d state=%v reason=%q", positive, m.State(), m.Diagnostic())
	}
	if got, ok := m.Project("planted"); ok || got != "" {
		t.Fatalf("restricted API exposed virtual contents: %q", got)
	}
}

func simpleWorkspaceFixture(t *testing.T, root string) string {
	t.Helper()
	db := openWorkspaceFixture(t, root)
	workspaceExec(t, db, `CREATE TABLE conversation_summaries(conversation_id, workspace_uris);
INSERT INTO conversation_summaries VALUES('session','["file:///latest"]')`)
	workspaceClose(t, db)
	return filepath.Join(root, workspaceFixtureName)
}

func openWorkspaceFixture(t *testing.T, root string) *sqlite3.Conn {
	t.Helper()
	db, err := sqlite3.Open(filepath.Join(root, workspaceFixtureName))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func workspaceExec(t *testing.T, db *sqlite3.Conn, sql string) {
	t.Helper()
	if err := db.Exec(sql); err != nil {
		t.Fatal(err)
	}
}

func workspaceClose(t *testing.T, db *sqlite3.Conn) {
	t.Helper()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func assertWorkspaceProject(t *testing.T, m *WorkspaceMapping, session, want string) {
	t.Helper()
	if got, ok := m.Project(session); m.State() != WorkspaceLoaded || !ok || got != want {
		t.Fatalf("project for %q = %q/%v state=%v diagnostic=%q; want %q", session, got, ok, m.State(), m.Diagnostic(), want)
	}
}

type workspaceDiskFingerprint struct {
	Name  string
	Size  uint64
	MTime time.Time
	Hash  [32]byte
}

func workspaceDiskState(t *testing.T, root string) []workspaceDiskFingerprint {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	info, err := fsutil.InspectNoFollow(root)
	if err != nil {
		t.Fatal(err)
	}
	state := []workspaceDiskFingerprint{{Name: ".", Size: info.Size, MTime: info.Modified}}
	for _, entry := range entries {
		path := filepath.Join(root, entry.Name())
		info, err := fsutil.InspectNoFollow(path)
		if err != nil || info.IsDir || info.Reparse {
			t.Fatalf("unsafe synthetic entry %q: %v %v", path, info, err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		state = append(state, workspaceDiskFingerprint{entry.Name(), info.Size, info.Modified, sha256.Sum256(data)})
	}
	return state
}

func assertWorkspaceTreeUnchanged(t *testing.T, root string, before []workspaceDiskFingerprint) {
	t.Helper()
	if after := workspaceDiskState(t, root); !reflect.DeepEqual(before, after) {
		t.Fatalf("source files changed\nbefore %+v\nafter  %+v", before, after)
	}
}

func TestWorkspaceReadsWhileLiveSQLiteWALWriterIsOpen(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, workspaceFile)
	db, err := sqliteengine.OpenReadWrite(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE conversation_summaries (conversation_id TEXT PRIMARY KEY, workspace_uris TEXT);
		INSERT INTO conversation_summaries VALUES ('sess-live', '["file:///C:/repo/live-ws"]');`); err != nil {
		t.Fatal(err)
	}
	m := LoadWorkspace(root, "")
	if m.State() != WorkspaceLoaded {
		t.Fatalf("live WAL workspace failed: state=%v diagnostic=%q", m.State(), m.Diagnostic())
	}
	assertWorkspaceProject(t, m, "sess-live", "C:/repo/live-ws")
}
