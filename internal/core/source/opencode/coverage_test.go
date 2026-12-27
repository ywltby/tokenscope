package opencode

import "testing"

func TestCompactionModelEvidence(t *testing.T) {
	path, db := fixture(t)
	exec(t, db, `INSERT INTO session_message VALUES('a','s','assistant',1,5,8,?)`, data(tk(1, 1, 1, 1, 1)))
	for j, id := range []string{"msg_1", "msg_2", "msg_3"} {
		exec(t, db, `INSERT INTO session_message VALUES(?,'s','compaction',?,10,30,?)`, id, 2+j, `{"reason":"auto","status":"failed","tokens":`+tk(10, 2, 1, 0, 1)+`}`)
	}
	exec(t, db, `INSERT INTO event VALUES('evt_2','s',5,10,'session.compaction.started.1','{"sessionID":"s","reason":"auto"}'),('evt_9','s',6,30,'session.compaction.failed.1',?)`, `{"sessionID":"s","model":{"id":"confirmed"},"tokens":`+tk(10, 2, 1, 0, 1)+`}`)
	r := read(t, path)
	if len(r.Events) != 4 || !r.Events[0].ModelMissing || r.Events[1].Model != "confirmed" || !r.Events[2].ModelMissing || r.Stats.BadLines != 0 {
		t.Fatalf("%+v", r)
	}
	exec(t, db, `UPDATE event SET data=json_set(data,'$.tokens.input',12) WHERE id='evt_9'`)
	if r := read(t, path); !r.Events[1].ModelMissing {
		t.Fatal("inconsistent evidence accepted")
	}
}

func TestV2CountersDoNotInventRequests(t *testing.T) {
	path, db := fixture(t)
	exec(t, db, `ALTER TABLE session_v2 ADD COLUMN tokens_input INTEGER DEFAULT 10;
 ALTER TABLE session_v2 ADD COLUMN tokens_output INTEGER DEFAULT 3;
 ALTER TABLE session_v2 ADD COLUMN tokens_reasoning INTEGER DEFAULT 2;
 ALTER TABLE session_v2 ADD COLUMN tokens_cache_write INTEGER DEFAULT 0;
 ALTER TABLE session_v2 ADD COLUMN tokens_cache_read INTEGER DEFAULT 50;
 UPDATE session_v2 SET tokens_input=-1 WHERE id='c'`)
	r := read(t, path)
	if len(r.Events) != 0 || !r.Unattributed || len(r.Counters) != 3 || !r.Counters[0].Blocked || !r.Counters[1].Blocked || r.Counters[2].Blocked || r.Counters[2].Tokens.Output != 5 {
		t.Fatalf("%+v", r)
	}
	exec(t, db, `UPDATE session_v2 SET tokens_cache_read=51 WHERE id='s'`)
	next := read(t, path)
	if *next.ContentSHA256 == *r.ContentSHA256 {
		t.Fatal("session-only change skipped")
	}
}
