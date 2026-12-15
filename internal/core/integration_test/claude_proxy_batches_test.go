package integration_test

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/testutil"
)

// Replaying an independent snapshot must not cause a second repair.
func (c *proxyImportCase) stableReplay(rows ...portOverlapSQL) {
	c.t.Helper()
	p, r := c.submit(c.source(rows...))
	if p.WouldInsert+p.WouldUpdate+p.WouldMerge != 0 || p.HistoryGeneration != r.GenerationAfter {
		c.t.Fatalf("replay changed history: %+v", p)
	}
}

func TestClaudeProxyLateDeclaration(t *testing.T) {
	base := testutil.RecycledTempDir(t)
	for _, mode := range []string{"forward", "reverse", "pair", "pair-reverse", "terminal", "session-first", "missing-proof", "partial"} {
		t.Run(mode, func(t *testing.T) {
			c := newProxyImportCase(t, filepath.Join(base, mode))
			a, b := c.row("a", "proxy", "s", 100), c.row("session:x", "proxy", "s", 110)
			b.args[8] = 50
			x, y := c.row("session:x", "session_log", "s", 120), c.row("session:y", "session_log", "s", 130)
			if mode == "session-first" {
				c.submit(c.source(x))
			}
			c.submit(c.source(a, x))
			c.owner("s", "x", "a")
			if mode == "partial" {
				c.expectIdentityConflict(c.source(b))
				checkUpgradeReading(t, c.opts, "partial", 1, 130, 100)
				return
			}
			early := mode == "terminal" || mode == "missing-proof"
			if early {
				c.native("x", "s", "x", 120, 110)
				checkUpgradeReading(t, c.opts, "early", 1, 140, 110)
			}
			if mode == "missing-proof" {
				c.changeFixture("DELETE FROM history_meta WHERE key GLOB 'claude_proxy_proof:*'")
				c.expectIdentityConflict(c.source(a, b))
				return
			}
			rows := []portOverlapSQL{a, b}
			if mode == "reverse" || mode == "pair-reverse" {
				rows[0], rows[1] = b, a
			}
			pair := mode == "pair" || mode == "pair-reverse"
			if pair {
				rows = append(rows, y)
			}
			p, _ := c.submit(c.source(rows...))
			if p.WouldInsert != 1 || p.WouldMerge != 0 || p.WouldOverlap != 0 {
				t.Fatalf("two distinct proxies: %+v", p)
			}
			c.owner("s", "x", "session:x")
			if mode == "session-first" {
				c.checkSessionReceipt("x", "session:x", 1)
			}
			if early {
				checkUpgradeReading(t, c.opts, "declared", 2, 270, 210)
			} else {
				checkUpgradeReading(t, c.opts, "declared", 2, 310, 200)
			}
			c.stableReplay(rows...)
			c.native("x", "s", "x", 120, 110)
			total, input := 270, 210
			if pair {
				c.owner("s", "y", "a")
				c.native("y", "s", "y", 130, 120)
				total, input = 290, 230
			}
			checkUpgradeReading(t, c.opts, "native", 2, total, input)
			c.opts.Refresh = true
			checkUpgradeReading(t, c.opts, "force", 2, total, input)
			c.stableReplay(rows...)
		})
	}
}

func TestClaudeProxyDeclarationThenSeparateSessions(t *testing.T) {
	c := newProxyImportCase(t, testutil.RecycledTempDir(t))
	a, b := c.row("a", "proxy", "s", 100), c.row("session:x", "proxy", "s", 110)
	x, y := c.row("session:x", "session_log", "s", 120), c.row("session:y", "session_log", "s", 130)
	b.args[8] = 50
	c.submit(c.source(a, x))
	c.submit(c.source(b, a))
	c.submit(c.source(x, y))
	c.native("x", "s", "x", 120, 110)
	c.native("y", "s", "y", 130, 120)
	checkUpgradeReading(t, c.opts, "no common snapshot for a and y", 3, 420, 330)
	p, _ := c.submit(c.source(b, y, a))
	if p.WouldMerge != 1 || p.WouldRemoveTokens.Total().String() != "130" {
		t.Fatalf("lost independent terminal: %+v", p)
	}
	c.owner("s", "y", "a")
	c.owner("s", "x", "session:x")
	c.stableReplay(a, b, y)
	c.opts.Refresh = true
	checkUpgradeReading(t, c.opts, "force", 2, 290, 230)
}

func TestClaudeProxyDeclarationEvidenceChanged(t *testing.T) {
	c := newProxyImportCase(t, testutil.RecycledTempDir(t))
	a, b := c.row("a", "proxy", "s", 100), c.row("session:x", "proxy", "s", 110)
	x := c.row("session:x", "session_log", "s", 120)
	z := c.row("other", "proxy", "other", 5000)
	c.submit(c.source(a, x))
	im, db := portOverlapImporter(t, c.opts.DataDir)
	defer db.Close()
	p := portOverlapPreview(t, im, c.source(z, b, a), "Asia/Shanghai")
	// Simulate external damage that did not increment the generation.
	c.changeFixture("UPDATE usage_events SET cache_write_tokens='99'")
	if _, err := im.Commit(t.Context(), p.PlanID, history.KeepExisting, false); err == nil {
		t.Fatal("accepted changed source evidence")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	c.owner("s", "x", "a")
	checkUpgradeReading(t, c.opts, "rollback", 1, 229, 100)
}

func TestClaudeProxyPreviouslyJoinedDeclaration(t *testing.T) {
	base := testutil.RecycledTempDir(t)
	for _, mode := range []string{"raw", "native", "changed", "missing"} {
		t.Run(mode, func(t *testing.T) {
			c := newProxyImportCase(t, filepath.Join(base, mode))
			a, b := c.row("a", "proxy", "s", 100), c.row("session:x", "proxy", "s", 110)
			b.args[8] = 50
			x, y := c.row("session:x", "session_log", "s", 120), c.row("session:y", "session_log", "s", 130)
			_, first := c.submit(c.source(a, x))
			_, second := c.submit(c.source(a))
			// Recreate the two receipts, payload and aliases left by the old writer.
			c.changeFixture(`INSERT INTO event_origins(event_id,origin_kind,origin_key,app,import_run_id,parser_revision,source_model_raw,ts_precision_seconds)
				SELECT event_id,origin_kind,'ccs|claude|proxy|session:x',app,?,parser_revision,source_model_raw,ts_precision_seconds FROM event_origins`, second.RunID)
			c.changeFixture("UPDATE usage_events SET record_id='x',ts_seconds=?,cache_write_tokens='50'", b.args[12])
			c.changeFixture("UPDATE import_runs SET requests_updated=1 WHERE id=?", second.RunID)
			rows := []portOverlapSQL{b, a}
			if mode == "native" {
				c.native("x", "s", "x", 120, 110)
				checkUpgradeReading(t, c.opts, "early", 1, 140, 110)
			} else {
				c.changeFixture(`INSERT INTO event_aliases(event_id,app,identity_scheme,identity_value,created_generation)
					SELECT id,app,'claude-message','s|y',1 FROM usage_events`)
				rows = append(rows, y)
			}
			if mode == "changed" {
				a.args[8] = 99
				c.expectIdentityConflict(c.source(rows...))
				return
			}
			if mode == "missing" {
				c.expectIdentityConflict(c.source(b))
				return
			}
			p, _ := c.submit(c.source(rows...))
			if p.WouldInsert != 1 || p.WouldMerge != 0 {
				t.Fatalf("joined proxies not separated: %+v", p)
			}
			c.owner("s", "x", "session:x")
			c.stableReplay(rows...)
			if mode == "native" {
				checkUpgradeReading(t, c.opts, "full", 2, 270, 210)
			} else {
				c.owner("s", "y", "a")
				checkUpgradeReading(t, c.opts, "full", 2, 310, 200)
			}
			editPositionFixture(t, c.opts.DataDir, func(db *sql.DB) {
				for key, run := range map[string]int64{"a": first.RunID, "session:x": second.RunID} {
					var got int64
					err := db.QueryRow("SELECT import_run_id FROM event_origins WHERE origin_key=?", "ccs|claude|proxy|"+key).Scan(&got)
					if err != nil || got != run {
						t.Fatalf("wrong batch for %s: %d, %v", key, got, err)
					}
				}
			})
			c.native("x", "s", "x", 120, 110)
			c.native("y", "s", "y", 130, 120)
			if mode == "native" {
				c.submit(c.source(a, b, y))
			}
			c.opts.Refresh = true
			checkUpgradeReading(t, c.opts, "force", 2, 290, 230)
		})
	}
}

func TestClaudeProxyReplaySecondSession(t *testing.T) {
	base := testutil.RecycledTempDir(t)
	for _, mode := range []string{"cache", "zero", "overwritten"} {
		t.Run(mode, func(t *testing.T) {
			c := newProxyImportCase(t, filepath.Join(base, mode))
			a, b := c.row("a", "proxy", "s", 100), c.row("b", "proxy", "s", 650)
			x, y := c.row("session:x", "session_log", "s", 0), c.row("session:y", "session_log", "s", 550)
			one, both := 180, 320
			if mode == "zero" {
				one, both = 130, 260
			} else {
				a.args[8], b.args[8] = 50, 10
			}
			c.submit(c.source(x))
			c.submit(c.source(a, x))
			c.submit(c.source(a, x, y))
			p, yRun := c.submit(c.source(y))
			if mode == "overwritten" {
				// The earlier importer applied the newer session payload to x.
				c.changeFixture("UPDATE usage_events SET record_id='y',ts_seconds=?,cache_write_tokens='0'", y.args[12])
			} else {
				if p.WouldUpdate != 0 || p.WouldStale != 1 {
					t.Fatalf("session replaced proxy: %+v", p)
				}
				checkUpgradeReading(t, c.opts, "second", 1, one, 100)
			}
			c.submit(c.source(a, b, x, y))
			c.owner("s", "x", "a")
			c.owner("s", "y", "b")
			c.checkSessionReceipt("y", "b", yRun.RunID)
			checkUpgradeReading(t, c.opts, "full", 2, both, 200)
			c.stableReplay(y, x, b, a)
			c.native("x", "s", "x", 0, 110)
			c.native("y", "s", "y", 550, 120)
			checkUpgradeReading(t, c.opts, "native", 2, 290, 230)
			c.opts.Refresh = true
			checkUpgradeReading(t, c.opts, "force", 2, 290, 230)
		})
	}
}

func (c *proxyImportCase) checkSessionReceipt(id, proxy string, run int64) {
	c.t.Helper()
	editPositionFixture(c.t, c.opts.DataDir, func(db *sql.DB) {
		var n int
		err := db.QueryRow(`SELECT count(*) FROM event_origins s JOIN event_origins p USING(event_id)
			WHERE s.origin_key=? AND p.origin_key=? AND s.import_run_id=?`,
			"ccs|claude|session_log|session:"+id, "ccs|claude|proxy|"+proxy, run).Scan(&n)
		if err != nil || n != 1 {
			c.t.Fatalf("missing receipt for %q on %q (batch %d): %v", id, proxy, run, err)
		}
	})
}

func TestClaudeProxyLegacySessionReplay(t *testing.T) {
	base := testutil.RecycledTempDir(t)
	for _, mode := range []string{"session", "message", "duplicate", "reverse", "anonymous"} {
		t.Run(mode, func(t *testing.T) {
			c := newProxyImportCase(t, filepath.Join(base, mode))
			s, id := "s|v", "x"
			if mode == "message" {
				s, id = "s", "v|x"
			}
			a, x := c.row("a", "proxy", s, 100), c.row("session:"+id, "session_log", s, 120)
			a.args[8] = 50
			if mode == "anonymous" {
				a.args[11] = nil
			}
			z := c.row("z", "proxy", "other", 4000)
			z.args[5] = 700
			c.submit(c.source(a, x))
			dup := mode == "duplicate" || mode == "reverse" || mode == "anonymous"
			// Reconstruct both the original single alias and the two-row state
			// produced by a session-only replay on an earlier release.
			wire := s + "|" + id
			if dup {
				c.changeFixture("DELETE FROM event_aliases")
			} else {
				c.changeFixture("UPDATE event_aliases SET identity_value=?", wire)
			}
			_, r := c.submit(c.source(x))
			if dup {
				c.changeFixture(`INSERT INTO event_aliases(event_id,app,identity_scheme,identity_value,created_generation)
					SELECT id,app,'claude-message',?,0 FROM usage_events WHERE event_key='ccs|claude|proxy|a'`, wire)
			} else {
				checkUpgradeReading(t, c.opts, "session only", 1, 180, 100)
			}
			rows := []portOverlapSQL{a, x, z}
			if mode == "reverse" {
				rows = []portOverlapSQL{z, x, a}
			}
			p, _ := c.submit(c.source(rows...))
			if p.WouldInsert != 1 || dup && (p.WouldMerge != 1 || p.WouldRemoveTokens.Total().String() != "130") {
				t.Fatalf("unexpected merge: %+v", p)
			}
			c.checkSessionReceipt(id, "a", r.RunID)
			c.owner(s, id, "a")
			editPositionFixture(t, c.opts.DataDir, func(db *sql.DB) {
				var v string
				if err := db.QueryRow("SELECT identity_value FROM event_aliases WHERE identity_scheme='claude-message'").Scan(&v); err != nil || v != model.IdentityPair(s, id) {
					t.Fatalf("canonical alias = %q, err=%v", v, err)
				}
			})
			checkUpgradeReading(t, c.opts, "full", 2, 910, 800)
			c.stableReplay(rows...)
			c.native("x", s, id, 120, 110)
			checkUpgradeReading(t, c.opts, "native", 2, 870, 810)
			c.opts.Refresh = true
			checkUpgradeReading(t, c.opts, "force", 2, 870, 810)
		})
	}
}
