package integration_test

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestClaudeProxyDeclarationGroup(t *testing.T) {
	base := testutil.RecycledTempDir(t)
	for _, mode := range []string{"stay", "both-receipts", "session-first", "two", "two-reverse", "two-encoded"} {
		t.Run(mode, func(t *testing.T) {
			c := newProxyImportCase(t, filepath.Join(base, mode))
			s := "s"
			if mode == "two-encoded" {
				s = "s|t"
			}
			a, b := c.row("a", "proxy", s, 100), c.row("session:x", "proxy", s, 110)
			d := c.row("session:y", "proxy", s, 115)
			b.args[8], d.args[8] = 50, 10
			x, y := c.row("session:x", "session_log", s, 120), c.row("session:y", "session_log", s, 130)
			var xRun, yRun int64
			if mode == "session-first" {
				_, r := c.submit(c.source(y))
				yRun = r.RunID
				c.submit(c.source(a, y))
			}
			c.submit(c.source(a, x, y))
			if mode == "both-receipts" || mode == "two-reverse" {
				_, r := c.submit(c.source(x))
				xRun = r.RunID
			}
			if mode != "two" && yRun == 0 {
				_, r := c.submit(c.source(y))
				yRun = r.RunID
			}
			rows := []portOverlapSQL{a, b, y}
			owner, requests, mid, end := "a", 2, 310, 290
			if mode == "two" || mode == "two-reverse" || mode == "two-encoded" {
				rows = []portOverlapSQL{a, b, d}
				owner, requests, mid, end = "session:y", 3, 450, 420
				if mode == "two-reverse" {
					rows[0], rows[2] = d, a
				}
			}
			p, _ := c.submit(c.source(rows...))
			if p.WouldInsert != uint64(requests-1) || p.WouldMerge+p.WouldOverlap+p.RequestsRejected != 0 {
				t.Fatalf("unexpected declaration counts: %+v", p)
			}
			c.owner(s, "x", "session:x")
			c.owner(s, "y", owner)
			if xRun != 0 {
				c.checkSessionReceipt("x", "session:x", xRun)
			}
			if yRun != 0 {
				c.checkSessionReceipt("y", owner, yRun)
			}
			checkUpgradeReading(t, c.opts, "full", requests, mid, requests*100)
			c.stableReplay(rows...)
			c.native("x", s, "x", 120, 110)
			c.native("y", s, "y", 130, 120)
			checkUpgradeReading(t, c.opts, "native", requests, end, requests*100+30)
			c.opts.Refresh = true
			checkUpgradeReading(t, c.opts, "force", requests, end, requests*100+30)
			c.stableReplay(rows...)
			if files, err := filepath.Glob(filepath.Join(c.opts.DataDir, "history.db.correction-backup-*")); err != nil || len(files) != 1 {
				t.Fatalf("want one correction backup, got %v, %v", files, err)
			}
		})
	}
}

func TestClaudeProxyLegacyDeclaration(t *testing.T) {
	base := testutil.RecycledTempDir(t)
	for _, mode := range []string{"session", "message", "late", "existing", "existing-native", "group", "group-separate"} {
		t.Run(mode, func(t *testing.T) {
			c := newProxyImportCase(t, filepath.Join(base, mode))
			s, id := "s|t", "x"
			if mode == "message" {
				s, id = "s", "t|x"
			}
			a, b := c.row("a", "proxy", s, 100), c.row("session:"+id, "proxy", s, 110)
			b.args[8] = 50
			x, y := c.row("session:"+id, "session_log", s, 120), c.row("session:y", "session_log", s, 130)
			wire := s + "|" + id
			if mode == "group" || mode == "group-separate" {
				c.submit(c.source(a, x, y))
				c.changeFixture("UPDATE event_aliases SET identity_value=? WHERE identity_value=?", s+"|y", model.IdentityPair(s, "y"))
			} else {
				c.submit(c.source(a, x))
			}
			c.changeFixture("UPDATE event_aliases SET identity_value=? WHERE identity_value=?", wire, model.IdentityPair(s, id))
			existing := mode == "existing" || mode == "existing-native"
			if existing {
				// Reproduce a previous import leaving the two spellings on different proxies.
				c.changeFixture("DELETE FROM event_aliases WHERE identity_value=?", wire)
				c.submit(c.source(a, b))
				c.changeFixture(`INSERT INTO event_aliases(event_id,app,identity_scheme,identity_value,created_generation)
					SELECT id,app,'claude-message',?,0 FROM usage_events WHERE event_key='ccs|claude|proxy|a'`, wire)
			}
			if mode == "late" {
				c.submit(c.source(b, a))
			}
			var yRun int64
			if mode == "late" || existing || mode == "group-separate" {
				_, r := c.submit(c.source(y))
				yRun = r.RunID
			}
			if mode == "existing-native" {
				c.native("x", s, id, 120, 110)
				c.native("y", s, "y", 130, 120)
				checkUpgradeReading(t, c.opts, "before repair", 3, 420, 330)
			}
			rows := []portOverlapSQL{y, b, a}
			p, _ := c.submit(c.source(rows...))
			if yRun != 0 {
				if p.WouldMerge != 1 || p.WouldRemoveTokens.Total().String() != "130" {
					t.Fatalf("wrong correction: %+v", p)
				}
				c.checkSessionReceipt("y", "a", yRun)
			}
			c.owner(s, id, "session:"+id)
			c.owner(s, "y", "a")
			editPositionFixture(t, c.opts.DataDir, func(db *sql.DB) {
				var value string
				err := db.QueryRow("SELECT identity_value FROM event_aliases WHERE identity_value IN (?,?)", wire, model.IdentityPair(s, id)).Scan(&value)
				if err != nil || value != model.IdentityPair(s, id) {
					t.Fatalf("expected canonical spelling, got %q: %v", value, err)
				}
			})
			c.stableReplay(rows...)
			if mode != "existing-native" {
				checkUpgradeReading(t, c.opts, "full", 2, 310, 200)
				c.native("x", s, id, 120, 110)
				c.native("y", s, "y", 130, 120)
			}
			checkUpgradeReading(t, c.opts, "native", 2, 290, 230)
			c.opts.Refresh = true
			checkUpgradeReading(t, c.opts, "force", 2, 290, 230)
			c.stableReplay(rows...)
		})
	}
}

func TestClaudeProxyDeclarationRetainsLegacyMessages(t *testing.T) {
	c := newProxyImportCase(t, testutil.RecycledTempDir(t))
	s := "s|t"
	a, b := c.row("a", "proxy", s, 100), c.row("session:x", "proxy", s, 110)
	x, y, z := c.row("session:x", "session_log", s, 120), c.row("session:y", "session_log", s, 130), c.row("session:z", "session_log", s, 140)
	c.submit(c.source(a, x, y, z))
	for _, id := range []string{"x", "y", "z"} {
		c.changeFixture("UPDATE event_aliases SET identity_value=? WHERE identity_value=?", s+"|"+id, model.IdentityPair(s, id))
	}
	c.submit(c.source(a, b, y, z))
	c.owner(s, "y", "a")
	c.owner(s, "z", "a")
	// A partial upgrade could have left both spellings on the same event.
	c.changeFixture(`INSERT INTO event_aliases(event_id,app,identity_scheme,identity_value,created_generation)
		SELECT event_id,app,identity_scheme,?,created_generation FROM event_aliases WHERE identity_value=?`, s+"|y", model.IdentityPair(s, "y"))
	rows := []portOverlapSQL{a, b, c.row("session:y", "proxy", s, 115), c.row("session:z", "proxy", s, 125)}
	c.submit(c.source(rows...))
	for _, id := range []string{"x", "y", "z"} {
		c.owner(s, id, "session:"+id)
	}
	c.stableReplay(rows...)
}

func TestClaudeProxyDeclarationSeparateOwner(t *testing.T) {
	base := testutil.RecycledTempDir(t)
	for _, mode := range []string{"session", "terminal", "wrong-usage", "wrong-cache"} {
		t.Run(mode, func(t *testing.T) {
			c := newProxyImportCase(t, filepath.Join(base, mode))
			s := "s|t"
			a, b := c.row("a", "proxy", s, 100), c.row("session:x", "proxy", s, 110)
			b.args[8] = 50
			x, y := c.row("session:x", "session_log", s, 120), c.row("session:y", "session_log", s, 130)
			c.submit(c.source(a, x, y))
			for _, id := range []string{"x", "y"} {
				c.changeFixture("UPDATE event_aliases SET identity_value=? WHERE identity_value=?", s+"|"+id, model.IdentityPair(s, id))
			}
			if mode == "wrong-usage" {
				x.args[5] = 900
			} else if mode == "wrong-cache" {
				x.args[8] = 10
			}
			_, r := c.submit(c.source(x, y))
			rows := []portOverlapSQL{b, y, a}
			if strings.HasPrefix(mode, "wrong-") {
				c.expectIdentityConflict(c.source(rows...))
				return
			}
			if mode == "terminal" {
				c.native("x", s, "x", 120, 110)
				checkUpgradeReading(t, c.opts, "before", 3, 400, 310)
			}
			c.submit(c.source(rows...))
			c.checkSessionReceipt("x", "session:x", r.RunID)
			c.checkSessionReceipt("y", "a", r.RunID)
			if mode == "session" {
				checkUpgradeReading(t, c.opts, "proxy", 2, 310, 200)
				c.native("x", s, "x", 120, 110)
			}
			c.native("y", s, "y", 130, 120)
			c.opts.Refresh = true
			checkUpgradeReading(t, c.opts, "force", 2, 290, 230)
			c.stableReplay(rows...)
		})
	}
}

func TestClaudeProxyDeclarationCopy(t *testing.T) {
	c := newProxyImportCase(t, testutil.RecycledTempDir(t))
	a, b := c.row("a", "proxy", "s", 100), c.row("session:x", "proxy", "s", 110)
	c.submit(c.source(a, c.row("session:x", "session_log", "s", 120)))
	line := portReviewClaudeLine("s", "x", c.at.Add(122*time.Second).Format(time.RFC3339), proxyTestModel, 110, 30)
	portWrite(t, filepath.Join(c.root, "logs", "p", "x.jsonl"), strings.Replace(line, `"message":`, `"requestId":"req","uuid":"u","message":`, 1))
	checkUpgradeReading(t, c.opts, "before", 1, 140, 110)
	im, db := portOverlapImporter(t, c.opts.DataDir)
	p := portOverlapPreview(t, im, c.source(a, b), "Asia/Shanghai")
	c.changeFixture("UPDATE event_aliases SET identity_value=identity_value||'!' WHERE identity_scheme='claude-copy'")
	_, err := im.Commit(t.Context(), p.PlanID, history.KeepExisting, false)
	db.Close()
	if err == nil {
		t.Fatal("accepted changed terminal copy proof")
	}
	c.owner("s", "x", "a")
	c.expectIdentityConflict(c.source(a, b))
	c.changeFixture("UPDATE event_aliases SET identity_value=rtrim(identity_value,'!') WHERE identity_scheme='claude-copy'")
	c.submit(c.source(a, b))
	editPositionFixture(t, c.opts.DataDir, func(db *sql.DB) {
		var key string
		err := db.QueryRow(`SELECT o.origin_key FROM event_aliases a JOIN event_origins o USING(event_id)
			WHERE a.identity_scheme='claude-copy' AND o.origin_kind='ccs_request'`).Scan(&key)
		if err != nil || key != "ccs|claude|proxy|session:x" {
			t.Fatalf("copy belongs to %q: %v", key, err)
		}
	})
	c.opts.Refresh = true
	checkUpgradeReading(t, c.opts, "force", 2, 270, 210)
	c.stableReplay(a, b)
}

func TestClaudeProxyDeclarationFirstAllocation(t *testing.T) {
	base := testutil.RecycledTempDir(t)
	for _, mode := range []string{"receipts", "session-first", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			c := newProxyImportCase(t, filepath.Join(base, mode))
			s := "s"
			if mode == "legacy" {
				s = "s|t"
			}
			a, b, e := c.row("a", "proxy", s, 100), c.row("session:x", "proxy", s, 110), c.row("e", "proxy", s, 725)
			x, y, z := c.row("session:x", "session_log", s, 120), c.row("session:y", "session_log", s, 550), c.row("session:z", "session_log", s, 10)
			var run int64
			if mode == "session-first" {
				_, r := c.submit(c.source(y))
				run = r.RunID
				c.submit(c.source(a, y))
			}
			c.submit(c.source(a, x, y))
			if mode == "legacy" {
				for _, id := range []string{"x", "y"} {
					c.changeFixture("UPDATE event_aliases SET identity_value=? WHERE identity_value=?", s+"|"+id, model.IdentityPair(s, id))
				}
			} else if mode == "receipts" {
				_, r := c.submit(c.source(x, y))
				run = r.RunID
			}
			// B claims x. Only A is close enough to z, so y must move to E now.
			rows := []portOverlapSQL{a, b, e, y, z}
			c.submit(c.source(rows...))
			c.owner(s, "y", "e")
			c.owner(s, "z", "a")
			if mode == "receipts" {
				c.checkSessionReceipt("x", "session:x", run)
			}
			if run != 0 {
				c.checkSessionReceipt("y", "e", run)
			}
			c.native("x", s, "x", 120, 110)
			c.native("y", s, "y", 550, 120)
			c.native("z", s, "z", 10, 130)
			c.opts.Refresh = true
			checkUpgradeReading(t, c.opts, "first", 3, 450, 360)
			c.stableReplay(rows...)
		})
	}
}

func TestClaudeProxyDeclarationRequiresProof(t *testing.T) {
	base := testutil.RecycledTempDir(t)
	for _, mode := range []string{"incomplete", "unknown-receipt", "legacy-partial", "legacy-changed", "legacy-ambiguous", "legacy-collision"} {
		t.Run(mode, func(t *testing.T) {
			c := newProxyImportCase(t, filepath.Join(base, mode))
			s := "s|t"
			a, b := c.row("a", "proxy", s, 100), c.row("session:x", "proxy", s, 110)
			x, y := c.row("session:x", "session_log", s, 120), c.row("session:y", "session_log", s, 130)
			switch mode {
			case "incomplete", "unknown-receipt":
				c.submit(c.source(a, x, y))
				if mode == "incomplete" {
					c.expectIdentityConflict(c.source(a, b))
				} else {
					c.submit(c.source(y))
					c.changeFixture("UPDATE event_origins SET origin_key='ccs|claude|session_log|session:other' WHERE origin_key='ccs|claude|session_log|session:y'")
					c.expectIdentityConflict(c.source(a, b, y))
				}
			default:
				if mode == "legacy-ambiguous" {
					a.args[11] = nil
				}
				c.submit(c.source(a, x))
				c.changeFixture("UPDATE event_aliases SET identity_value=?", s+"|x")
				switch mode {
				case "legacy-partial":
					c.expectIdentityConflict(c.source(b))
				case "legacy-changed":
					a.args[8] = 90
					c.expectIdentityConflict(c.source(a, b))
				case "legacy-ambiguous":
					c.expectIdentityConflict(c.source(a, b))
				case "legacy-collision":
					// (s|t, x) and (s, t|x) have the same old spelling.
					other := c.row("session:t|x", "proxy", "s", 110)
					c.submit(c.source(a, other))
					c.owner("s|t", "x", "a")
					checkUpgradeReading(t, c.opts, "independent", 2, 260, 200)
					return
				}
			}
			checkUpgradeReading(t, c.opts, "unchanged", 1, 130, 100)
		})
	}
}

func TestClaudeProxyDeclarationGroupChangedAfterPreview(t *testing.T) {
	c := newProxyImportCase(t, testutil.RecycledTempDir(t))
	a, b := c.row("a", "proxy", "s", 100), c.row("session:x", "proxy", "s", 110)
	x, y := c.row("session:x", "session_log", "s", 120), c.row("session:y", "session_log", "s", 130)
	z := c.row("session:z", "session_log", "s", 140)
	c.submit(c.source(a, x, y))
	im, db := portOverlapImporter(t, c.opts.DataDir)
	defer db.Close()
	p := portOverlapPreview(t, im, c.source(a, b, y, z), "Asia/Shanghai")
	// A different retained message is also present in the new snapshot.
	// Count and payload alone cannot detect the changed history.
	c.changeFixture("UPDATE event_aliases SET identity_value='s|z' WHERE identity_value='s|y'")
	if _, err := im.Commit(t.Context(), p.PlanID, history.KeepExisting, false); err == nil {
		t.Fatal("accepted a different historical alias set")
	}
	c.owner("s", "x", "a")
	c.owner("s", "z", "a")
}
