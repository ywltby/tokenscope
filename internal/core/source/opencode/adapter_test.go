package opencode

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

const schema = `
CREATE TABLE session(id TEXT PRIMARY KEY,directory TEXT,time_created INTEGER);
CREATE TABLE message(id TEXT PRIMARY KEY,session_id TEXT,time_created INTEGER,time_updated INTEGER,data TEXT);
CREATE TABLE session_v2(id TEXT PRIMARY KEY,directory TEXT,time_created INTEGER,fork_session_id TEXT,fork_boundary TEXT,parent_id TEXT);
CREATE TABLE session_message(id TEXT PRIMARY KEY,session_id TEXT,type TEXT,seq INTEGER,time_created INTEGER,time_updated INTEGER,data TEXT);
CREATE TABLE event(id TEXT PRIMARY KEY,aggregate_id TEXT,seq INTEGER,created INTEGER,type TEXT,data TEXT);
INSERT INTO session VALUES('s','C:/proj',1);
INSERT INTO session_v2 VALUES('s','C:/proj',1,NULL,NULL,NULL),('f','C:/fork',100,'s','{"type":"after","messageID":"a"}',NULL),('c','C:/child',100,NULL,NULL,'s');`

func fixture(t *testing.T) (string, *sql.DB) {
	t.Helper()
	path := filepath.Join(testutil.RecycledTempDir(t), "opencode.db")
	db, err := sqliteengine.OpenReadWrite(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	exec(t, db, schema)
	return path, db
}
func exec(t *testing.T, db *sql.DB, stmt string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), stmt, args...); err != nil {
		t.Fatal(err)
	}
}
func tk(i, o, r, w, h int) string {
	return fmt.Sprintf(`{"input":%d,"output":%d,"reasoning":%d,"cache":{"write":%d,"read":%d}}`, i, o, r, w, h)
}
func data(tokens string) string {
	return `{"time":{"completed":1700000000088},"model":{"id":"Vendor/Raw-ID","variant":"high"},"tokens":` + tokens + `}`
}
func read(t *testing.T, path string) Result {
	t.Helper()
	r, err := Read(context.Background(), path, "", MaxEvents, MaxBytes)
	if err != nil {
		t.Fatal(err)
	}
	return r
}
func TestMixedLayoutsAndRecordedUsage(t *testing.T) {
	path, db := fixture(t)
	msg := data(tk(100, 20, 5, 7, 50))
	for _, id := range []string{"a", "inflight", "b"} {
		v := strings.Replace(msg, `"model":`, `"role":"assistant","modelID":"old","model":`, 1)
		if id == "b" {
			v = strings.Replace(v, tk(100, 20, 5, 7, 50), tk(10, 1, 1, 0, 1), 1)
		}
		exec(t, db, "INSERT INTO message VALUES(?,'s',10,15,?)", id, v)
	}
	exec(t, db, "INSERT INTO session_message VALUES('a','s','assistant',1,10,15,?)", msg)
	exec(t, db, "INSERT INTO session_message VALUES('inflight','s','assistant',2,20,25,?)", strings.Replace(msg, "completed", "created", 1))
	exec(t, db, "INSERT INTO session_message VALUES('forked','f','assistant',1,10,15,?)", msg)
	exec(t, db, "INSERT INTO session_message VALUES('native','f','assistant',2,100,112,?)", data(tk(9, 1, 0, 2, 3)))
	exec(t, db, "INSERT INTO session_message VALUES('sub','c','assistant',1,115,120,?)", data(tk(12, 2, 1, 2, 4)))
	exec(t, db, "INSERT INTO session_message VALUES('zero','s','assistant',3,19,25,?)", data(tk(0, 0, 0, 0, 0)))
	exec(t, db, "INSERT INTO session_message VALUES('user','s','user',4,20,30,?)", msg)
	exec(t, db, "INSERT INTO session_message VALUES('zip','s','compaction',5,90,98,?)", `{"status":"completed","tokens":`+tk(25, 5, 1, 1, 3)+`}`)
	for i, u := range []struct{ kind, usage string }{{"compaction", tk(10, 3, 0, 1, 1)}, {"compaction", tk(15, 2, 1, 0, 2)}, {"title", tk(4, 1, 0, 0, 1)}, {"generate", tk(3, 2, 1, 0, 0)}} {
		exec(t, db, "INSERT INTO event VALUES(?,'s',?,?,'session.usage.recorded.1',?)", fmt.Sprint(i), i, 80+i, `{"sessionID":"s","source":"`+u.kind+`","tokens":`+u.usage+`}`)
	}
	check := func(n int, want model.TokenCounts) string {
		t.Helper()
		r := read(t, path)
		var got model.TokenCounts
		var found bool
		for _, e := range r.Events {
			var err error
			got, err = got.CheckedAdd(e.TokenCounts())
			if err != nil {
				t.Fatal(err)
			}
			if e.SessionID == "s" && e.TS.UnixMilli() == 10 && e.Model == "Vendor/Raw-ID" && e.RequestSettings.ReasoningEffort == "high" {
				found = true
			}
		}
		if !found || len(r.Events) != n || got != want || r.Stats.BadLines != 0 {
			t.Fatalf("got %d events %+v, stats %+v, raw=%t", len(r.Events), got, r.Stats, found)
		}
		return *r.ContentSHA256
	}
	base := model.TokenCounts{Input: 163, Output: 41, CacheWrite: 12, CacheRead: 62}
	if check(8, base) != check(8, base) {
		t.Fatal("unstable projection")
	}
	exec(t, db, "UPDATE session_message SET data=?,time_updated=50 WHERE id='inflight'", msg)
	check(9, model.TokenCounts{Input: 263, Output: 66, CacheWrite: 19, CacheRead: 112})
	exec(t, db, "UPDATE session_message SET data=? WHERE id='inflight'", data(tk(100, 24, 5, 7, 50)))
	check(9, model.TokenCounts{Input: 263, Output: 70, CacheWrite: 19, CacheRead: 112})
}

func TestCompactionFallbackAndInvalidRows(t *testing.T) {
	path, db := fixture(t)
	exec(t, db, "INSERT INTO session_message VALUES('zip','s','compaction',1,10,20,?)", `{"status":"failed","tokens":`+tk(10, 2, 1, 3, 5)+`}`)
	for i, v := range []string{"{", data(tk(-1, 1, 1, 1, 1)), data(`{"input":1,"input":3,"output":2,"reasoning":1,"cache":{"read":1,"write":2}}`), data(strings.Replace(tk(1, 1, 1, 1, 1), "1,\"reasoning", "18446744073709551615,\"reasoning", 1))} {
		exec(t, db, "INSERT INTO session_message VALUES(?,'s','assistant',?,11,22,?)", fmt.Sprint(i), i+2, v)
	}
	r := read(t, path)
	if len(r.Events) != 1 || !r.Events[0].ModelMissing || r.Events[0].OutputTokens != 3 || r.Stats.BadLines != 4 {
		t.Fatalf("%+v %+v", r.Events, r.Stats)
	}
}
