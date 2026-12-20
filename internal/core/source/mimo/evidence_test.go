package mimo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
)

func TestMiMoStepEvidenceAndBrokenRelationships(t *testing.T) {
	p := fixture(t)
	exec(t, p, `INSERT INTO part SELECT 'p4','other',message_id,data FROM part WHERE id='p1';
 INSERT INTO part SELECT 'p5',session_id,'gone',data FROM part WHERE id='p1';
 UPDATE message SET data=json_set(data,'$.agent','max','$.error',json_object(),'$.overheadUsages',80) WHERE id='b';`)
	r := read(t, p)
	if len(r.Events) != 2 || r.Pending != 2 || r.MaxMode != 1 || r.Events[0].OutputTokens != 2 {
		t.Fatal(r)
	}
	exec(t, p, `DELETE FROM part WHERE id IN('p4','p5'); UPDATE part SET data='{"type":"step-finish","tokens":null}' WHERE id='p1'`)
	if r := read(t, p); len(r.Events) != 2 || r.Pending != 1 {
		t.Fatal(r)
	}
	exec(t, p, `UPDATE message SET data=json_set(data,'$.tokens.total',99) WHERE id='b';
 UPDATE message SET data=json_set(data,'$.tokens.output',-1) WHERE id='d'`)
	if r := read(t, p); len(r.Events) != 0 || r.Stats.BadLines != 2 {
		t.Fatal(r)
	}
}

func TestMiMoForkOnlyHoldsTheCopiedPrefix(t *testing.T) {
	p := fixture(t)
	exec(t, p, `UPDATE message SET data=json_set(data,'$.parentID','u') WHERE id='b';
 INSERT INTO session VALUES ('f','C:/work',2000);
 INSERT INTO message SELECT 'new-'||id,'f',agent_id,time_created,json_set(data,'$.parentID','new-u') FROM message WHERE id IN ('a','b');
 INSERT INTO message VALUES('new-u','f','main',1001,'{"role":"user"}');
 INSERT INTO message SELECT 'next','f',agent_id,3000,json_set(data,'$.tokens.input',20) FROM message WHERE id='d';
 INSERT INTO session VALUES ('independent','C:/work',1000);
 INSERT INTO message SELECT 'independent','independent',agent_id,time_created,data FROM message WHERE id='b';`)
	r := read(t, p)
	if len(r.Events) != 5 || r.Forks != 2 {
		t.Fatal(r)
	}
	for _, e := range r.Events {
		if e.SessionID == "f" && e.RecordID != "next" {
			t.Fatal(e)
		}
	}
	// A single matching request does not prove a clone. Correctly framed IDs
	// with both time clues still isolate a copied prefix without an original.
	id := fmt.Sprintf("msg_g%016x123456789", uint64(2100)<<12)
	if !copiedTime(id, 1002, 2000) || copiedTime(id, 2000, 2000) || copiedTime("msg_gBAD", 1002, 2000) {
		t.Fatal(id)
	}
	exec(t, p, fmt.Sprintf(`DELETE FROM message WHERE id='new-b';UPDATE message SET id='%s' WHERE id='new-a'`, id))
	if r := read(t, p); r.Forks != 1 || len(r.Events) != 5 {
		t.Fatal(r)
	}
}

func TestMiMoActorHistoryUsesCreationBoundary(t *testing.T) {
	p := fixture(t)
	exec(t, p, `INSERT INTO actor_registry VALUES ('s','worker','main',1003),('s','cycle','cycle',1002);
 UPDATE message SET data=json_set(data,'$.path.cwd','D:/parent') WHERE id='a';
 UPDATE message SET data=json_set(data,'$.path.cwd','E:/later') WHERE id='c';
 UPDATE message SET time_created=1010,data=json_remove(data,'$.path.cwd') WHERE id='b';
 INSERT INTO message SELECT 'cycle','s','cycle',1011,data FROM message WHERE id='b';
 INSERT INTO message SELECT 'alone','gone','new',1011,data FROM message WHERE id='b';
 INSERT INTO message SELECT 'late','s','main',1012,json_set(data,'$.path.cwd','D:/later/sub') FROM message WHERE id='b';`)
	byID := func() map[string]model.UsageEvent {
		m := map[string]model.UsageEvent{}
		for _, e := range read(t, p).Events {
			m[e.RecordID] = e
		}
		return m
	}
	m := byID()
	if m["b"].Project != "D:/parent" || m["b"].CWDEvidence != "inherited" || m["cycle"].Project != "C:/work" || m["alone"].Project != model.UnknownProject || m["late"].Project != "D:/later/sub" {
		t.Fatal(m)
	}
	if start := m["b"].SessionInitialCWD; start == nil || *start != "D:/parent" {
		t.Fatal("child must start in the parent's directory at creation")
	}
	exec(t, p, `UPDATE message SET data=json_set(data,'$.path.cwd','D:/parent/src') WHERE id='a';
 INSERT INTO message SELECT 'root',session_id,'main',1001,json_set(data,'$.path.cwd','D:/parent') FROM message WHERE id='c';
 INSERT INTO actor_registry VALUES ('s','nested','worker',1011);
 INSERT INTO message SELECT 'n','s','nested',1013,data FROM message WHERE id='b';`)
	m = byID()
	for _, id := range []string{"b", "n"} {
		e := m[id]
		if e.Project != "D:/parent" || e.SessionInitialCWD == nil || *e.SessionInitialCWD != "D:/parent/src" ||
			e.EventCWD == nil || *e.EventCWD != "D:/parent/src" || e.CWDEvidence != "inherited" {
			t.Fatalf("%s inherited the wrong parent snapshot: %+v", id, e)
		}
	}
	exec(t, p, `INSERT INTO message SELECT 'between','s','main',1011,json_set(data,'$.path.cwd','D:/later') FROM message WHERE id='b'`)
	if e := byID()["late"]; e.Project != "D:/later" || *e.EventCWD != "D:/later/sub" {
		t.Fatal(e)
	}
}

func TestMiMoVersionAndImportSafety(t *testing.T) {
	p := fixture(t)
	exec(t, p, `CREATE TABLE claude_import(session_id TEXT,message_ids TEXT); INSERT INTO claude_import VALUES('s','["b"]');
 ALTER TABLE message DROP COLUMN agent_id;DROP TABLE actor_registry;`)
	if r := read(t, p); len(r.Events) != 2 || len(r.Imported) != 2 {
		t.Fatal(r)
	}
	exec(t, p, `UPDATE external_import SET source='unrecognized'`)
	if _, err := Read(t.Context(), p, "", 100, MaxRoundBytes); !errors.Is(err, ErrSchema) {
		t.Fatal(err)
	}
	exec(t, p, `DROP TABLE external_import;DROP TABLE claude_import`)
	if r := read(t, p); len(r.Events) != 4 {
		t.Fatal(r)
	}
	exec(t, p, `ALTER TABLE part RENAME TO hidden;CREATE VIEW part AS SELECT * FROM hidden`)
	if _, err := Read(t.Context(), p, "", 100, MaxRoundBytes); !errors.Is(err, ErrSchema) {
		t.Fatal(err)
	}
}

func TestMiMoLiveWALAndFileIdentity(t *testing.T) {
	p := fixture(t)
	first := read(t, p)
	owner := first.Events[0].MiMoSource
	if strings.HasPrefix(owner, "path:") || owner == "" {
		t.Fatal("file identity unavailable")
	}
	q := filepath.Join(filepath.Dir(p), "renamed.db")
	if err := os.Rename(p, q); err != nil {
		t.Fatal(err)
	}
	if read(t, q).Events[0].MiMoSource != owner {
		t.Fatal("rename lost identity")
	}
	for _, s := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Stat(q + s); !os.IsNotExist(err) {
			t.Fatal("unexpected sidecar", s, err)
		}
	}
	db, err := sqliteengine.OpenReadWrite(q, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.ExecContext(t.Context(), "VACUUM INTO ?", p); err != nil {
		t.Fatal(err)
	}
	if read(t, p).Events[0].MiMoSource == owner {
		t.Fatal("copy adopted original identity")
	}
	apply := func(sql string) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
	}
	apply(`PRAGMA journal_mode=WAL;PRAGMA wal_autocheckpoint=0;
 DELETE FROM message WHERE id<>'c'; DELETE FROM part; DELETE FROM external_import;`)
	check := func(n int, pending uint64) {
		t.Helper()
		r := read(t, q)
		if len(r.Events) != n || r.Pending != pending || n == 1 && (r.Events[0].MiMoSource != owner || r.Events[0].InputTokens != 100) {
			t.Fatal(r)
		}
	}
	check(0, 0)
	apply(`INSERT INTO part VALUES('step','s','c','{"type":"step-finish","tokens":{"input":100,"output":0,"reasoning":0,"cache":{"read":0,"write":0}}}')`)
	check(0, 1)
	apply(`BEGIN IMMEDIATE;UPDATE message SET data=json_set(data,'$.tokens.input',100)`)
	check(0, 1)
	apply("COMMIT")
	check(1, 0)
	apply(`UPDATE message SET data=json_set(data,'$.time.completed',1009); PRAGMA wal_checkpoint(TRUNCATE)`)
	check(1, 0)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = Read(ctx, q, "", 100, MaxRoundBytes); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestMiMoDamagedStepCannotBecomeUnverifiedUsage(t *testing.T) {
	p := fixture(t)
	for _, sql := range []string{
		"UPDATE part SET data=data || ' trailing' WHERE id='p1'",
		`UPDATE part SET session_id=NULL, data=(SELECT json_object('type','step-finish','tokens',json_extract(data,'$.tokens')) FROM message WHERE id='a') WHERE id='p1'`,
		"UPDATE part SET session_id='s',data='{bad' WHERE id='p1'",
		"UPDATE part SET data='{\"type\":\"step-finish\",\"tokens\":{}}' WHERE id='p1'",
	} {
		exec(t, p, sql)
		r := read(t, p)
		if len(r.Events) != 2 || r.Pending != 1 || r.Unverified != 2 {
			t.Fatalf("damaged step became usage: events=%d unresolved=%d unverified=%d", len(r.Events), r.Pending, r.Unverified)
		}
	}
}

func TestMiMoStagingLimitsIncludeEvidence(t *testing.T) {
	p := fixture(t)
	exec(t, p, `INSERT INTO part SELECT 'cloned',session_id,message_id,data FROM part WHERE id='p1'`)
	r := read(t, p)
	n := len(r.Events) + len(r.Imported) + len(r.Deferred)
	if n != 4 || r.StagedBytes == 0 {
		t.Fatal(r)
	}
	for _, delta := range []int{-1, 0, 1} {
		for _, counts := range []bool{false, true} {
			limit, space := n, r.StagedBytes
			if counts {
				limit += delta
			} else {
				space += int64(delta)
			}
			got, err := Read(t.Context(), p, "", limit, space)
			if delta < 0 {
				if !errors.Is(err, ErrBudget) || len(got.Events)+len(got.Imported)+len(got.Deferred) != 0 {
					t.Fatal(err, got)
				}
			} else if err != nil || *got.ContentSHA256 != *r.ContentSHA256 {
				t.Fatal(err, got)
			}
		}
	}
}

func TestMiMoSingleRowLimitIsReportedBeforeStaging(t *testing.T) {
	p := fixture(t)
	exec(t, p, fmt.Sprintf("UPDATE part SET data=printf('%%.*c',%d,'t') WHERE id='p2'", maxRow+1))
	got, err := Read(t.Context(), p, "", MaxRoundEvents, MaxRoundBytes)
	var b *BudgetError
	if !errors.As(err, &b) || b.Unit != "row_bytes" || b.Actual != maxRow+1 || b.Limit != maxRow || len(got.Events) != 0 {
		t.Fatal(got, err)
	}
}

func TestMiMoDirectoryBoundariesAndEqualIndependentRequests(t *testing.T) {
	p := fixture(t)
	exec(t, p, `DELETE FROM part; DELETE FROM message WHERE id<>'d'; DELETE FROM external_import;
 UPDATE message SET data=json_set(data,'$.path.cwd','C:/work/a') WHERE id='d';`)
	want := []struct{ dir, root, cwd, evidence string }{
		{"c:/work/a/b", "C:/work", "C:/work/a/b", "direct"},
		{"C:/work2", "C:/work2", "C:/work2", "direct"},
		{"file:///D:/test%2520dir", "D:/test%20dir", "D:/test%20dir", "direct"},
		{"../ambiguous", "D:/test%20dir", "D:/test%20dir", "previous"},
		{"D:/test%20dir/src", "D:/test%20dir", "D:/test%20dir/src", "direct"},
		{"C:/work/a", "C:/work/a", "C:/work/a", "direct"},
		{"//HOST/share", "//host/share", "//host/share", "direct"},
		{"//host/share/a", "//host/share", "//host/share/a", "direct"},
	}
	for i := len(want) - 1; i >= 0; i-- {
		exec(t, p, fmt.Sprintf(`INSERT INTO message SELECT 'e%d', session_id,agent_id,time_created,json_set(data,'$.path.cwd','%s') FROM message WHERE id='d'`, i, want[i].dir))
	}
	got := read(t, p)
	if len(got.Events) != len(want)+1 || got.Forks != 0 {
		t.Fatal("equal requests were collapsed", len(got.Events), got.Forks)
	}
	for i, w := range want {
		e := got.Events[i+1]
		if e.Project != w.root || e.EventCWD == nil || *e.EventCWD != w.cwd || e.CWDEvidence != w.evidence || e.SessionInitialCWD == nil || *e.SessionInitialCWD != "C:/work" {
			t.Fatalf("index %d: want %+v, got %+v", i, w, e)
		}
	}
}

func TestMiMoMaxModeOnlyCountsPersistedWinner(t *testing.T) {
	p := fixture(t)
	exec(t, p, `DELETE FROM part; DELETE FROM external_import; DELETE FROM message WHERE id <> 'b';
 UPDATE message SET data=json_set(data,'$.agent','max','$.tokens.input',100,'$.tokens.output',0,'$.overheadUsages',json('[{"input":70},{"input":10}]'));
 CREATE TABLE event(data TEXT);
 INSERT INTO event VALUES('{"type":"max-mode-overhead","tokens":{"input":80,"cache":{"read":0}}}');
 INSERT INTO part SELECT 'p',session_id,id,json_object('type','step-finish','tokens',json_extract(data,'$.tokens')) FROM message;`)
	for i, sql := range []string{
		"SELECT 1",
		`DELETE FROM event; UPDATE message SET data=json_remove(data,'$.overheadUsages')`,
		`UPDATE message SET data=json_set(data,'$.agent','normal')`,
	} {
		exec(t, p, sql)
		got := read(t, p)
		if len(got.Events) != 1 || got.Events[0].InputTokens != 100 || got.Events[0].OutputTokens != 0 ||
			got.Unverified != 0 || got.Pending != 0 || (got.MaxMode == 1) != (i < 2) {
			t.Fatalf("case %d: unexpected Max Mode total or evidence: %+v", i, got)
		}
	}
}

func TestMiMoLongForkChecksTopologyAndLeavesContinuationIndependent(t *testing.T) {
	p := fixture(t)
	// Descending IDs exercise engine order across a long copied prefix.
	exec(t, p, `DELETE FROM external_import; DELETE FROM part; DELETE FROM message WHERE id NOT IN ('u','a');
 INSERT INTO session VALUES('clone','C:/work',3000);
 WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<1100)
 INSERT INTO message SELECT printf('z%04d',1101-i),'s','main',1002+i,data FROM n,message WHERE id='a';
 INSERT INTO message SELECT 'copied-u','clone','main',time_created,data FROM message WHERE id='u';
 INSERT INTO message SELECT 'copied-'||id,'clone','main',time_created,json_set(data,'$.parentID','copied-u') FROM message WHERE session_id='s' AND id<>'u';
 INSERT INTO message SELECT 'independent','clone','main',3100,json_set(data,'$.parentID','copied-u') FROM message WHERE id='a';`)
	got := read(t, p)
	if len(got.Events) != 1102 || got.Forks != 1101 || len(got.Deferred) != 1101 || got.Events[0].RecordID != "independent" {
		t.Fatalf("long fork changed totals: events=%d forks=%d held=%d", len(got.Events), got.Forks, len(got.Deferred))
	}
	exec(t, p, `UPDATE message SET data=json_set(data,'$.parentID','missing') WHERE id='copied-z1098'`)
	got = read(t, p)
	if got.Forks != 3 || len(got.Events) != 2200 {
		t.Fatalf("broken parent link did not end the copied prefix: events=%d forks=%d", len(got.Events), got.Forks)
	}
}
