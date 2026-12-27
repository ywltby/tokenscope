package e2e

import (
	"database/sql"
	"path/filepath"
	"slices"
	"time"
)

func privacyOpenCodePath(c *Case) string {
	return filepath.Join(c.Root, "sources", "opencode", "opencode.db")
}

func seedPrivacyOpenCode(c *Case) error {
	return writeBusinessSQLite(privacyOpenCodePath(c), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(c.Ctx, `CREATE TABLE session_v2(id TEXT PRIMARY KEY,directory TEXT,time_created INTEGER,fork_session_id TEXT,
 tokens_input INTEGER,tokens_output INTEGER,tokens_reasoning INTEGER,tokens_cache_write INTEGER,tokens_cache_read INTEGER);
 CREATE TABLE session_message(id TEXT PRIMARY KEY,session_id TEXT,type TEXT,seq INTEGER,time_created INTEGER,time_updated INTEGER,data TEXT);
 INSERT INTO session_v2 VALUES('s','C:/acceptance/opencode',1,NULL,40,20,3,7,50);
 INSERT INTO session_message VALUES('m','s','assistant',1,1796169600123,1796169600124,
 '{"model":{"id":"fixture-open","variant":"high"},"time":{"completed":1796169600124},"tokens":{"input":10,"output":20,"reasoning":3,"cache":{"write":7,"read":50}}}');`)
		return err
	})
}

func checkOpenCode(s *Session) error {
	if err := businessAppFilter(s, "OpenCode"); err != nil {
		return err
	}
	if err := uiWaitRequests(s, 1, 12*time.Second); err != nil {
		return err
	}
	if _, err := businessFindRow(s, "Aggregation", "OpenCode totals", func(r businessTableRow) bool {
		return len(r.Text) >= 6 && r.Text[0] != "Total" && slices.Equal(r.Text[1:6], []string{"67", "23", "7", "50", "1"})
	}); err != nil {
		return err
	}
	_, err := businessFindRow(s, "Request details", "OpenCode raw model and usage", func(r businessTableRow) bool {
		return len(r.Text) >= 8 && slices.Equal(r.Text[1:8], []string{"OpenCode", "fixture-open", "C:/acceptance/opencode", "67", "23", "7", "50"})
	})
	return err
}

func checkRevision12Sources(s *Session) error {
	if err := privacyCheckQoder(s); err != nil {
		return err
	}
	if err := checkOpenCode(s); err != nil {
		return err
	}
	return businessAppFilter(s, "All apps")
}
