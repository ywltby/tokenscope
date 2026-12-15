package integration_test

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

// Older releases moved the terminal and its positions but recorded neither
// a digest of the covered proxy nor any updates on that import.
func (c *proxyImportCase) oldTransfer() {
	c.t.Helper()
	c.changeFixture("DELETE FROM history_meta WHERE key GLOB 'claude_proxy_proof:*'")
	c.changeFixture("UPDATE import_runs SET requests_unchanged=requests_unchanged+requests_updated, requests_updated=0 WHERE id=(SELECT max(id) FROM import_runs)")
}

func (c *proxyImportCase) invalidateProof() {
	c.t.Helper()
	files, err := filepath.Glob(filepath.Join(c.opts.DataDir, "history.db.correction-backup-*"))
	if err != nil || len(files) == 0 {
		c.t.Fatalf("no prior backup: %v", err)
	}
	for _, path := range files {
		db, err := sqliteengine.OpenReadWrite(path, time.Second)
		if err != nil {
			c.t.Fatal(err)
		}
		_, err = db.Exec("UPDATE history_meta SET value='different' WHERE key GLOB 'claude_winner_key:*'")
		if closeErr := db.Close(); closeErr != nil {
			c.t.Fatal(closeErr)
		}
		if err != nil {
			c.t.Fatal(err)
		}
	}
}

func TestClaudeProxyRecoverOldCacheTransfer(t *testing.T) {
	base := testutil.RecycledTempDir(t)
	for _, mode := range []string{"proved", "other-winner", "changed-after-preview", "later-update", "unrelated-history"} {
		t.Run(mode, func(t *testing.T) {
			c := newProxyImportCase(t, filepath.Join(base, mode))
			a, b, third := c.row("a", "proxy", "s", 100), c.row("b", "proxy", "s", 650), c.row("c", "proxy", "s", 1200)
			x, y, z := c.row("session:x", "session_log", "s", 0), c.row("session:y", "session_log", "s", 550), c.row("session:z", "session_log", "s", 1100)
			full := c.source(a, b, third, x, y, z)
			c.submit(full)
			c.changeFixture(`UPDATE event_aliases SET event_id=(SELECT id FROM usage_events
				WHERE event_key='ccs|claude|proxy|'||CASE identity_value WHEN 's|z' THEN 'b' ELSE 'a' END)`)
			c.native("z", "s", "z", 1100, 130)
			checkUpgradeReading(t, c.opts, "before", 3, 420, 330)
			c.changeFixture("DELETE FROM history_meta WHERE key GLOB 'claude_proxy_proof:*'")
			c.submit(full)
			c.oldTransfer()
			if mode == "later-update" {
				b.args[8] = 1000
				p, _ := c.submit(c.source(a, b, third, x, y, z))
				if p.WouldUpdate != 1 {
					t.Fatalf("expected a regular source update: %+v", p)
				}
			} else {
				c.changeFixture("UPDATE usage_events SET cache_write_tokens='1000' WHERE event_key='ccs|claude|proxy|b'")
			}
			checkUpgradeReading(t, c.opts, "inflated", 3, 1420, 330)
			switch mode {
			case "other-winner":
				c.invalidateProof()
			case "unrelated-history":
				c.changeFixture("UPDATE history_meta SET value='different' WHERE key='created_utc'")
			case "changed-after-preview":
				im, db := portOverlapImporter(t, c.opts.DataDir)
				p := portOverlapPreview(t, im, full, "Asia/Shanghai")
				if p.WouldCorrect != 1 {
					t.Fatalf("missing preview: %+v", p)
				}
				c.invalidateProof()
				_, err := im.Commit(t.Context(), p.PlanID, history.KeepExisting, false)
				if err == nil || !strings.Contains(err.Error(), "身份冲突") {
					t.Fatalf("changed evidence committed: %v", err)
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
			}
			p, _ := c.submit(full)
			if mode != "proved" {
				if p.WouldCorrect != 0 || p.WouldUpdate != 0 || p.WouldStale != 1 {
					t.Fatalf("unproved update: %+v", p)
				}
				checkUpgradeReading(t, c.opts, "preserved", 3, 1420, 330)
				return
			}
			if p.WouldUpdate != 1 || p.WouldCorrect != 1 || p.WouldDecreaseTokens.CacheWrite.String() != "1000" || p.WouldMerge != 0 {
				t.Fatalf("missing cache correction: %+v", p)
			}
			c.owner("s", "z", "c")
			p, _ = c.submit(full)
			if p.WouldCorrect != 0 || p.WouldUpdate != 0 {
				t.Fatalf("repeated correction: %+v", p)
			}
			c.opts.Refresh = true
			checkUpgradeReading(t, c.opts, "restored", 3, 420, 330)
		})
	}
}

func TestClaudeProxyRecoverOldAnonymousTransfer(t *testing.T) {
	c := newProxyImportCase(t, testutil.RecycledTempDir(t))
	a, b := c.row("a", "proxy", "", 100), c.row("b", "proxy", "s|m", 650)
	x, y := c.row("session:m|one", "session_log", "s", 0), c.row("session:one", "session_log", "s|m", 550)
	c.submit(c.source(a, x))
	c.submit(c.source(b, y))
	c.changeFixture("UPDATE event_aliases SET identity_value='s|m|one' WHERE identity_value=?", model.IdentityPair("s", "m|one"))
	c.native("y", "s|m", "one", 550, 120)
	readUpgradeSummary(t, c.opts, "promoted")
	c.changeFixture("DELETE FROM history_meta WHERE key GLOB 'claude_proxy_proof:*'")
	editPositionFixture(t, c.opts.DataDir, func(db *sql.DB) {
		if err := sqliteengine.VacuumInto(t.Context(), db, filepath.Join(c.opts.DataDir, "history.db.correction-backup-20261130T121212Z-1")); err != nil {
			t.Fatal(err)
		}
	})
	// Reproduce the old mistake by supplying a false session to the old
	// owner only for this transition. Its original backup has no session.
	fake := c.row("a", "proxy", "s|m", 100)
	c.changeFixture("UPDATE usage_events SET session_id='s|m' WHERE event_key='ccs|claude|proxy|a'")
	c.submit(c.source(fake, b, y))
	c.oldTransfer()
	c.native("x", "s", "m|one", 0, 110)
	checkUpgradeReading(t, c.opts, "duplicated", 3, 420, 330)
	full := c.source(b, y, a, x)
	p, _ := c.submit(full)
	if p.WouldMerge != 1 || p.WouldRemoveTokens.Total().String() != "130" || p.WouldCorrect != 2 {
		t.Fatalf("missing recovery: %+v", p)
	}
	c.owner("s", "m|one", "a")
	c.owner("s|m", "one", "b")
	c.submit(full)
	c.opts.Refresh = true
	checkUpgradeReading(t, c.opts, "restored", 2, 290, 230)
}
