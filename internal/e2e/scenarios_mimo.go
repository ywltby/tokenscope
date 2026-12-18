package e2e

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
)

func privacyMiMoPath(c *Case) string {
	return filepath.Join(c.Root, "sources", "mimocode", "mimocode.db")
}

func seedPrivacyMiMo(c *Case) error {
	p := privacyMiMoPath(c)
	if err := privacyRequireFreshSQLite(p); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		return err
	}
	db, err := sqliteengine.OpenReadWrite(p, time.Second)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(c.Ctx, `CREATE TABLE session(id TEXT PRIMARY KEY,directory TEXT,time_created INTEGER);
 CREATE TABLE message(id TEXT PRIMARY KEY,session_id TEXT,agent_id TEXT,time_created INTEGER,data TEXT);
 CREATE TABLE part(id TEXT PRIMARY KEY,session_id TEXT,message_id TEXT,data TEXT);
 INSERT INTO session VALUES('m1','C:/mimo/demo',1796169590000);
 INSERT INTO message VALUES('a','m1','main',1796169600000,'{"role":"assistant","modelID":"mimo-sample","path":{"cwd":"C:/mimo/demo/src"},"tokens":{"input":10,"output":20,"reasoning":3,"cache":{"read":40,"write":5},"total":78}}');
 INSERT INTO part VALUES('p','m1','a','{"type":"step-finish","tokens":{"input":10,"output":20,"reasoning":3,"cache":{"read":40,"write":5},"total":78}}');`)
	return errors.Join(err, db.Close())
}

func privacyCheckMiMo(s *Session, shot string) error {
	if err := businessAppFilter(s, "Xiaomi MiMo"); err != nil {
		return err
	}
	if err := uiWaitRequests(s, 1, 12*time.Second); err != nil {
		return err
	}
	if err := businessGroupBy(s, "By model", "Usage by model"); err != nil {
		return err
	}
	if _, err := businessGroup(s, "mimo-sample", 1); err != nil {
		return err
	}
	_, err := businessFindRow(s, "Request details", "MiMo request with 55 total input, 23 output and cache subsets", func(r businessTableRow) bool {
		if !slices.Contains(r.Text, "mimo-sample") || !slices.Contains(r.Text, "C:/mimo/demo") {
			return false
		}
		for i := 0; i+4 <= len(r.Text); i++ {
			if slices.Equal(r.Text[i:i+4], []string{"55", "23", "5", "40"}) {
				return true
			}
		}
		return false
	})
	if err != nil {
		return err
	}
	const detail = "Request working directory · C:/mimo/demo/src\nInitial directory · C:/mimo/demo"
	btn, err := uiWaitNode(s, "MiMo working directory", func(n Node) bool {
		return n.Label == "C:/mimo/demo" && n.Supports("press") && strings.Contains(n.Description, detail)
	})
	if err != nil {
		return err
	}
	if err := s.Client.Act(s.Case.Ctx, s.Window, btn.ID, "press", nil); err != nil {
		return err
	}
	if _, err := businessWaitPopover(s, detail, []string{detail}); err != nil {
		return err
	}
	if err := s.Capture(shot); err != nil {
		return err
	}
	if err := s.Key("Escape"); err != nil {
		return err
	}
	return s.WaitGone(detail)
}

func miMoFacts(c *Case) ([]privacyProjectionRow, error) {
	rows, err := privacyReadProjection(c, "mimo")
	if err != nil {
		return nil, err
	}
	if len(rows) != 1 || rows[0].ID < 1 || rows[0].Session != "m1" || rows[0].Record != "a" || rows[0].Model != "mimo-sample" ||
		rows[0].Input != "10" || rows[0].Output != "23" || rows[0].Write != "5" || rows[0].Read != "40" {
		return nil, fmt.Errorf("unexpected persisted MiMo usage: %+v", rows)
	}
	return rows, nil
}
