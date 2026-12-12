package zcode

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ncruces/go-sqlite3"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func fixtureDDL(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(testutil.CheckoutRoot(t), "testdata", "fixtures", "zcode", "ledger.sql"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func createFixture(t *testing.T, path, ddl string) {
	t.Helper()
	c, err := sqlite3.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(c.Exec(ddl), c.Close()); err != nil {
		t.Fatal(err)
	}
}

func readFixture(t *testing.T, path string, events int, bytes int64) (Result, error) {
	t.Helper()
	return Read(t.Context(), path, "", events, bytes)
}

func TestLedgerProtectedProjection(t *testing.T) {
	path := filepath.Join(testutil.RecycledTempDir(t), "db.sqlite")
	createFixture(t, path, fixtureDDL(t))
	got, err := readFixture(t, path, MaxRoundEvents, MaxRoundBytes)
	if err != nil {
		t.Fatal(err)
	}
	if got.SizeBytes == 0 {
		t.Fatal("source file size was lost when the snapshot was closed")
	}
	if len(got.Events) != 2 || got.Stats.LinesSeen != 5 || got.Stats.SkippedZeroUsage != 2 || !got.Running || got.StagedBytes <= 0 {
		t.Fatalf("initial ledger: %+v", got)
	}
	var sum uint64
	for _, e := range got.Events {
		sum += e.InputTokens + e.OutputTokens + e.CacheReadTokens + e.CacheWriteTokens
		if e.Agent.String() != "zcode" || e.Project != "C:/fixture/project" || e.SourcePath != strings.ToLower(path) || e.SessionID != "s" || e.SessionInitialCWD != nil || e.EventCWD != nil {
			t.Fatalf("identity or project: %+v", e)
		}
		if e.RecordID == "A" && (e.InputTokens != 500 || e.CacheReadTokens != 300 || e.CacheWriteTokens != 200 || e.OutputTokens != 100 || e.Model != "example" || e.TS.UnixMilli() != 1700000000123) {
			t.Fatalf("A: %+v", e)
		}
	}
	if sum != 1143 {
		t.Fatalf("sum = %d", sum)
	}
	createFixture(t, path, "UPDATE model_usage SET status='completed' WHERE id='B'")
	next, err := readFixture(t, path, MaxRoundEvents, MaxRoundBytes)
	if err != nil || next.Running || len(next.Events) != 3 {
		t.Fatalf("updated ledger: %+v, %v", next, err)
	}
}

func TestInvalidAndUnknownRows(t *testing.T) {
	path := filepath.Join(testutil.RecycledTempDir(t), "db.sqlite")
	createFixture(t, path, fixtureDDL(t)+`
	DELETE FROM model_usage;
	INSERT INTO model_usage VALUES
	('valid','missing',NULL,1,'cancelled',1,2,1,0,0,'x'),
	('bad1','s','m',1,'error',NULL,0,0,0,0,'x'),
	('bad2','s','m',1,'error',3,0,3,1,0,'x'),
	('bad3','s','m',1,'error',-1,2,0,0,0,'x'),
	('bad4','s','m',1,'error',0.5,2,0,0,0,'x'),
	('bad5','s','m',1,'unknown',12,2,0,0,0,'x'),
	('bad6','s','m',0,'completed',12,2,0,0,0,'x'),
	('bad7','s','m',1,NULL,12,2,0,0,0,'x'),
	(' ','s','m',1,'completed',12,2,0,0,0,'x'),
	('bad9','s','m',253402300800000,'completed',12,2,0,0,0,'x'),
	(x'41','s','m',1,'completed',12,2,0,0,0,'x'),
	('bad-session',x'73','m',1,'completed',12,2,0,0,0,'x'),
	(CAST(x'ff' AS TEXT),'s','m',1,'completed',12,2,0,0,0,'x'),
	('bad-nul'||char(0),'s','m',1,'completed',12,2,0,0,0,'x');`)
	got, err := readFixture(t, path, MaxRoundEvents, MaxRoundBytes)
	if err != nil || len(got.Events) != 1 || got.Stats.BadLines != 13 {
		t.Fatalf("%+v %v", got, err)
	}
	if e := got.Events[0]; e.Project != model.UnknownProject || e.Model != model.UnknownModel {
		t.Fatalf("fallbacks: %+v", e)
	}
}

func TestZCodeModelPlaceholdersAndSessionDigest(t *testing.T) {
	path := filepath.Join(testutil.RecycledTempDir(t), "db.sqlite")
	createFixture(t, path, fixtureDDL(t)+`
	DELETE FROM model_usage;
	INSERT INTO model_usage VALUES
	('a','','-',1,'completed',100,0,0,0,0,'x'),
	('b','s','-._',1,'completed',5,0,0,0,0,'x'),
	('c','s','vendor/M_1.2:beta',1,'completed',6,0,0,0,0,'x'),
	('d','s','a',1,'completed',7,0,0,0,0,'x'),
	('e','s','',1,'completed',8,0,0,0,0,'x'),
	('f','s','-',1,'running',9,0,0,0,0,'x');`)
	got, err := readFixture(t, path, MaxRoundEvents, MaxRoundBytes)
	if err != nil || len(got.Events) != 5 || !got.Running || got.Stats.BadLines != 0 {
		t.Fatalf("ledger %+v / %v", got, err)
	}
	for i, want := range []string{model.UnknownModel, model.UnknownModel, "vendor/M_1.2:beta", "a", model.UnknownModel} {
		if got.Events[i].Model != want {
			t.Errorf("event %d, model %q want %q", i, got.Events[i].Model, want)
		}
	}
	createFixture(t, path, "UPDATE model_usage SET session_id=NULL WHERE id='a'")
	next, err := readFixture(t, path, MaxRoundEvents, MaxRoundBytes)
	if err != nil || *next.ContentSHA256 == *got.ContentSHA256 {
		t.Errorf("digest ignored SQL NULL vs empty session: %v", err)
	}
}

func TestSchemaAndBudget(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	ddl := fixtureDDL(t)
	for _, tc := range []struct {
		name, sql string
		want      error
	}{
		{"missing", "CREATE TABLE message(data TEXT);", ErrMissingLedger},
		{"wrong", "CREATE TABLE model_usage(id TEXT);", ErrSchema},
		{"view", "CREATE VIEW model_usage AS SELECT 'x' AS id;", ErrSchema},
		{"duplicate-ledger-id", ddl + "ALTER TABLE model_usage RENAME TO original; CREATE TABLE model_usage AS SELECT * FROM original; INSERT INTO model_usage SELECT * FROM original WHERE id='A';", ErrSchema},
		{"generated", ddl + "ALTER TABLE model_usage DROP COLUMN model_id; ALTER TABLE model_usage ADD COLUMN model_id TEXT GENERATED ALWAYS AS (logical_request_id) VIRTUAL;", ErrSchema},
		{"no-session", ddl + "DROP TABLE session;", nil},
		{"session-view", ddl + "ALTER TABLE session RENAME TO private; CREATE VIEW session AS SELECT * FROM private;", nil},
		{"session-no-pk", ddl + "ALTER TABLE session RENAME TO spare; CREATE TABLE session AS SELECT * FROM spare; INSERT INTO session SELECT * FROM spare;", nil},
		{"session-composite", ddl + "DROP TABLE session; CREATE TABLE session(id TEXT,directory TEXT,PRIMARY KEY(id,directory)); INSERT INTO session VALUES('s','/a'),('s','/b');", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(root, tc.name+".sqlite")
			createFixture(t, path, tc.sql)
			got, err := readFixture(t, path, MaxRoundEvents, MaxRoundBytes)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err=%v, want %v", err, tc.want)
			}
			if tc.want == nil && (len(got.Events) != 2 || got.Events[0].Project != model.UnknownProject) {
				t.Fatalf("project fallback: %+v", got)
			}
		})
	}
	path := filepath.Join(root, "budget.sqlite")
	createFixture(t, path, ddl)
	for _, budget := range []struct {
		events int
		bytes  int64
	}{{1, MaxRoundBytes}, {MaxRoundEvents, 1}} {
		got, err := readFixture(t, path, budget.events, budget.bytes)
		if !errors.Is(err, ErrStageLimit) || len(got.Events) != 0 || got.StagedBytes != 0 {
			t.Fatalf("partial stage: %+v, %v", got, err)
		}
		var detail *StageLimitError
		if !errors.As(err, &detail) || detail.Actual <= detail.Limit ||
			(detail.Unit != "events" && detail.Unit != "bytes") {
			t.Fatalf("missing staging size and limit: %v", err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Read(ctx, path, "", MaxRoundEvents, MaxRoundBytes); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := Read(t.Context(), filepath.Join(root, "absent.sqlite"), "", MaxRoundEvents, MaxRoundBytes); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if _, err := Read(t.Context(), path, filepath.Join(root, "other"), MaxRoundEvents, MaxRoundBytes); err == nil {
		t.Fatal("escaped acceptance scope")
	}
	if err := os.WriteFile(path+"-journal", []byte("dirty"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(t.Context(), path, "", MaxRoundEvents, MaxRoundBytes); !errors.Is(err, sqliteengine.ErrHotJournal) {
		t.Fatalf("journal error: %v", err)
	}
}

func TestProjectJoinUsesTheExactSessionID(t *testing.T) {
	path := filepath.Join(testutil.RecycledTempDir(t), "case.sqlite")
	createFixture(t, path, fixtureDDL(t)+`
		DROP TABLE session;
		CREATE TABLE session(id TEXT COLLATE NOCASE, directory TEXT, PRIMARY KEY(id COLLATE BINARY));
		INSERT INTO session VALUES('s','/project-a'),('S','/project-b');`)
	got, err := readFixture(t, path, MaxRoundEvents, MaxRoundBytes)
	if err != nil || len(got.Events) != 2 || got.Stats.LinesSeen != 5 {
		t.Fatalf("ledger IDs or counts changed in the directory join: %+v %v", got, err)
	}
	for _, e := range got.Events {
		if e.Project != "/project-a" {
			t.Fatalf("project must match the exact session ID: %+v", e)
		}
	}
}
