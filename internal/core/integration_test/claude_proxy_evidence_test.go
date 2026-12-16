package integration_test

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/ccsimport"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func (c *proxyImportCase) changeFixture(query string, args ...any) {
	c.t.Helper()
	editPositionFixture(c.t, c.opts.DataDir, func(db *sql.DB) {
		result, err := db.Exec(query, args...)
		if err != nil {
			c.t.Fatal(err)
		}
		if n, err := result.RowsAffected(); err != nil || n == 0 {
			c.t.Fatalf("no fixture rows changed: %v", err)
		}
	})
}

func (c *proxyImportCase) expectIdentityConflict(path string) {
	c.t.Helper()
	im, db := portOverlapImporter(c.t, c.opts.DataDir)
	defer db.Close()
	_, err := im.Preview(c.t.Context(), path, ccsimport.PreviewOptions{SourceDayTimezone: "Asia/Shanghai", MaxSourceBytes: 2 << 20})
	if err == nil || !strings.Contains(err.Error(), "身份冲突") {
		c.t.Fatalf("expected an identity conflict before restoring unverified usage, got %v", err)
	}
}

func TestClaudeProxyNativeRestoration(t *testing.T) {
	base := testutil.RecycledTempDir(t)
	for _, mode := range []string{"changed", "changed-split", "increase", "decrease"} {
		t.Run(mode, func(t *testing.T) {
			c := newProxyImportCase(t, filepath.Join(base, mode))
			s := "s"
			if mode == "changed-split" {
				s = "s|v"
			}
			a, b, third := c.row("a", "proxy", s, 100), c.row("b", "proxy", s, 650), c.row("c", "proxy", s, 1200)
			x, y, z := c.row("session:x", "session_log", s, 0), c.row("session:y", "session_log", s, 550), c.row("session:z", "session_log", s, 1100)
			before, after := 420, 420
			if mode == "increase" {
				b.args[8], after = 50, 470
			}
			if mode == "decrease" {
				third.args[8], before = 50, 470
			}
			rows := []portOverlapSQL{a, b, third, x, y, z}
			if mode == "changed-split" {
				rows = []portOverlapSQL{a, b, y}
			}
			full := c.source(rows...)
			c.submit(full)
			if mode == "changed-split" {
				c.changeFixture("UPDATE event_aliases SET identity_value='s|v|y'")
				c.changeFixture(`INSERT INTO event_aliases(event_id, app, identity_scheme, identity_value, created_generation)
					SELECT id,app,'claude-message',?,1 FROM usage_events WHERE event_key='ccs|claude|proxy|b'`, model.IdentityPair(s, "y"))
				c.native("y", s, "y", 550, 120)
				checkUpgradeReading(t, c.opts, "split", 2, 280, 220)
			} else {
				// Reproduce the historical allocation x,y -> A and z -> B.
				c.changeFixture(`UPDATE event_aliases SET event_id=(SELECT id FROM usage_events
					WHERE event_key='ccs|claude|proxy|'||CASE identity_value WHEN 's|z' THEN 'b' ELSE 'a' END)`)
				c.native("z", s, "z", 1100, 130)
				checkUpgradeReading(t, c.opts, "before", 3, before, 330)
			}
			if strings.HasPrefix(mode, "changed") {
				b.args[8] = 1000
				c.expectIdentityConflict(c.source(rows...))
				if mode == "changed-split" {
					checkUpgradeReading(t, c.opts, "unchanged", 2, 280, 220)
					c.submit(full)
					c.owner(s, "y", "a")
					checkUpgradeReading(t, c.opts, "restored", 2, 280, 220)
					return
				}
				c.owner(s, "z", "b")
				checkUpgradeReading(t, c.opts, "unchanged", 3, before, 330)
			}
			p, _ := c.submit(full)
			c.owner(s, "y", "b")
			c.owner(s, "z", "c")
			checkUpgradeReading(t, c.opts, "restored", 3, after, 330)
			if p.WouldUpdate != 2 || p.WouldCorrect != 2 || p.WouldUnchanged != 1 || p.WouldMerge != 0 || !p.NetNewTokens.Total().IsZero() {
				t.Fatalf("native transfer must report both changed rows: %+v", p)
			}
			increase, decrease := "0", "0"
			if after > before {
				increase = "50"
			} else if after < before {
				decrease = "50"
			}
			if p.WouldIncreaseTokens.Total().String() != increase || p.WouldIncreaseTokens.CacheWrite.String() != increase ||
				p.WouldDecreaseTokens.Total().String() != decrease || p.WouldDecreaseTokens.CacheWrite.String() != decrease {
				t.Fatalf("incorrect change for %d -> %d: %+v", before, after, p)
			}
			p, _ = c.submit(full)
			if p.WouldUpdate != 0 || p.WouldCorrect != 0 || !p.WouldIncreaseTokens.Total().IsZero() || !p.WouldDecreaseTokens.Total().IsZero() {
				t.Fatalf("repeated update: %+v", p)
			}
			c.opts.Refresh = true
			checkUpgradeReading(t, c.opts, "force", 3, after, 330)
		})
	}
}

func TestClaudeProxyLegacyComponents(t *testing.T) {
	base := testutil.RecycledTempDir(t)
	for _, mode := range []string{"two-spellings", "anonymous-spellings", "collision", "partial-native", "single-claim"} {
		t.Run(mode, func(t *testing.T) {
			c := newProxyImportCase(t, filepath.Join(base, mode))
			s1, s2, id := "s|m", "s|m", "x"
			if mode == "collision" || mode == "partial-native" {
				s1, id = "s", "m|one"
			}
			a, b := c.row("a", "proxy", s1, 100), c.row("b", "proxy", s2, 650)
			x, y := c.row("session:"+id, "session_log", s1, 0), c.row("session:one", "session_log", s2, 550)
			switch mode {
			case "single-claim":
				c.submit(c.source(a, b, y))
			case "two-spellings", "anonymous-spellings":
				if mode == "anonymous-spellings" {
					a.args[11] = nil
				}
				c.submit(c.source(a, x, y))
				c.changeFixture("UPDATE event_aliases SET identity_value=CASE identity_value WHEN ? THEN 's|m|x' ELSE 's|m|one' END", model.IdentityPair(s1, id))
			default:
				a.args[11] = nil
				c.submit(c.source(a, x))
				if mode == "partial-native" {
					c.submit(c.source(b, y))
				}
				c.changeFixture("UPDATE event_aliases SET identity_value='s|m|one' WHERE identity_value=?", model.IdentityPair(s1, id))
				if mode == "partial-native" {
					c.native("y", s2, "one", 550, 120)
					// The other spelling is still ambiguous until x arrives.
					if r := readUpgradeSummary(t, c.opts, "before"); r.Totals.Requests != 2 || r.Totals.Tokens.Total().String() != "280" {
						t.Fatalf("before: %+v", r.Totals)
					}
					c.submit(c.source(a, b, y))
					editPositionFixture(t, c.opts.DataDir, func(db *sql.DB) {
						var n int
						err := db.QueryRow(`SELECT count(*) FROM usage_events e JOIN event_origins o ON o.event_id=e.id
							JOIN history_meta m ON m.key='claude_winner_key:'||e.id AND m.value=o.origin_key
							WHERE e.event_key='ccs|claude|proxy|b' AND o.origin_kind='native_file'`).Scan(&n)
						if err != nil || n != 1 {
							t.Fatalf("partial import moved canonical winner: %d, %v", n, err)
						}
					})
					c.native("x", s1, id, 0, 110)
					c.native("y", s2, "one", 550, 120)
					checkUpgradeReading(t, c.opts, "both terminals before full import", 2, 290, 230)
				}
			}
			u := c.row("unrelated", "proxy", "u", 3600)
			u.args[5] = 700
			full := c.source(u, y, x, b, a)
			_, r := c.submit(full)
			c.owner(s1, id, "a")
			c.owner(s2, "one", "b")
			_, again := c.submit(full)
			if r.GenerationAfter != again.GenerationAfter {
				t.Fatalf("identical snapshot required a second pass: %d -> %d", r.GenerationAfter, again.GenerationAfter)
			}
			c.native("x", s1, id, 0, 110)
			c.native("y", s2, "one", 550, 120)
			checkUpgradeReading(t, c.opts, "corrected", 3, 1020, 930)
		})
	}
}

func TestClaudeProxySingleOwnerWithTerminals(t *testing.T) {
	base := testutil.RecycledTempDir(t)
	for _, mode := range []string{"first", "reverse", "both", "late-proxy", "standalone", "legacy-session", "unverified", "legacy-update", "tie"} {
		t.Run(mode, func(t *testing.T) {
			c := newProxyImportCase(t, filepath.Join(base, mode))
			s := "s|m"
			a, b := c.row("a", "proxy", s, 100), c.row("b", "proxy", s, 650)
			x, y := c.row("session:x", "session_log", s, 0), c.row("session:y", "session_log", s, 550)
			if mode == "tie" {
				b.args[12] = a.args[12]
			}
			if mode == "late-proxy" {
				c.submit(c.source(a, y))
			} else {
				c.submit(c.source(a, b, y))
			}
			c.owner(s, "y", "a")
			if mode == "legacy-session" {
				c.submit(c.source(x))
				c.changeFixture("UPDATE event_aliases SET identity_value='s|m|x' WHERE identity_value=?", model.IdentityPair(s, "x"))
			}
			if mode == "legacy-update" {
				// The first batch alone cannot prove the last raw payload.
				edited := c.row("a", "proxy", s, 100)
				edited.args[8] = 50
				c.submit(c.source(edited, b, y))
				checkUpgradeReading(t, c.opts, "source update", 2, 310, 200)
			}
			if mode != "standalone" {
				c.native("y", s, "y", 550, 120)
			}
			if mode == "both" || mode == "late-proxy" || mode == "standalone" {
				c.native("x", s, "x", 0, 110)
			}
			readUpgradeSummary(t, c.opts, "before")
			if mode == "legacy-update" {
				c.changeFixture("DELETE FROM history_meta WHERE key GLOB 'claude_proxy_proof:*'")
			}
			if mode == "unverified" {
				a.args[8] = 25
			}
			full := c.source(a, b, x, y)
			if mode == "reverse" {
				full = c.source(y, x, b, a)
			}
			if mode == "unverified" || mode == "legacy-update" {
				c.expectIdentityConflict(full)
				c.owner(s, "y", "a")
				return
			}
			p, r := c.submit(full)
			if mode == "tie" {
				c.owner(s, "y", "a")
				c.owner(s, "x", "b")
				if p.WouldCorrect != 0 {
					t.Fatalf("moved an unforced terminal: %+v", p)
				}
				return
			}
			c.owner(s, "x", "a")
			c.owner(s, "y", "b")
			if mode == "both" || mode == "late-proxy" || mode == "standalone" || mode == "legacy-session" {
				if p.WouldMerge != 1 || p.WouldRemoveTokens.Total().String() != "130" {
					t.Fatalf("missing merge: %+v", p)
				}
			}
			if mode != "standalone" && (p.WouldCorrect == 0 || p.WouldCorrect+p.WouldInsert != 2) {
				t.Fatalf("wrong correction: %+v", p)
			}
			_, again := c.submit(full)
			if again.GenerationAfter != r.GenerationAfter {
				t.Fatal("allocation needed a second pass")
			}
			c.native("x", s, "x", 0, 110)
			c.native("y", s, "y", 550, 120)
			checkUpgradeReading(t, c.opts, "corrected", 2, 290, 230)
		})
	}
}

func TestClaudeProxyNewDonorsDisplaceSingleOwnerAlongChain(t *testing.T) {
	c := newProxyImportCase(t, testutil.RecycledTempDir(t))
	a, b, third := c.row("a", "proxy", "s", 100), c.row("b", "proxy", "s", 650), c.row("c", "proxy", "s", 1200)
	x, y, z := c.row("session:x", "session_log", "s", 0), c.row("session:y", "session_log", "s", 550), c.row("session:z", "session_log", "s", 1100)
	c.submit(c.source(a, b, third, z))
	c.owner("s", "z", "b")
	// Both new donors choose A. Only moving the old claim from B to C
	// makes room for y on B, even though B did not get another first choice.
	full := c.source(a, b, third, x, y, z)
	_, first := c.submit(full)
	c.owner("s", "x", "a")
	c.owner("s", "y", "b")
	c.owner("s", "z", "c")
	_, next := c.submit(full)
	if first.GenerationAfter != next.GenerationAfter {
		t.Fatal("second import changed the allocation")
	}
}

func TestClaudeProxyLegacyAnonymousChoice(t *testing.T) {
	c := newProxyImportCase(t, testutil.RecycledTempDir(t))
	s := "s|m"
	a, b := c.row("a", "proxy", "", 100), c.row("b", "proxy", s, 650)
	x, y := c.row("session:one", "session_log", s, 550), c.row("session:two", "session_log", s, 1100)
	c.submit(c.source(a, x))
	c.changeFixture("UPDATE event_aliases SET identity_value='s|m|one'")
	c.submit(c.source(b, a, x, y))
	c.owner(s, "one", "a")
	c.owner(s, "two", "b")
	c.native("one", s, "one", 550, 110)
	c.native("two", s, "two", 1100, 120)
	checkUpgradeReading(t, c.opts, "regular", 2, 290, 230)
}

func TestClaudeProxySessionPriority(t *testing.T) {
	base := testutil.RecycledTempDir(t)
	for _, mode := range []string{"complete-first", "session-first", "legacy-session", "legacy-both"} {
		t.Run(mode, func(t *testing.T) {
			c := newProxyImportCase(t, filepath.Join(base, mode))
			s := "s"
			if strings.HasPrefix(mode, "legacy") {
				s = "s|m"
			}
			a, x := c.row("a", "proxy", s, 100), c.row("session:one", "session_log", s, 120)
			a.args[8] = 50
			full := c.source(a, x)
			if mode != "complete-first" {
				c.submit(c.source(x))
				if s != "s" {
					c.changeFixture("UPDATE event_aliases SET identity_value='s|m|one'")
				}
				if mode == "legacy-both" {
					c.submit(c.source(a))
				}
			}
			p, _ := c.submit(full)
			checkUpgradeReading(t, c.opts, "complete", 1, 180, 100)
			if mode == "legacy-both" && (p.WouldMerge != 1 || p.WouldRemoveTokens.Total().String() != "130") {
				t.Fatalf("missing merge: %+v", p)
			}
			c.submit(c.source(x))
			checkUpgradeReading(t, c.opts, "session replay", 1, 180, 100)
			c.submit(full)
			c.owner(s, "one", "a")
			c.native("x", s, "one", 120, 110)
			checkUpgradeReading(t, c.opts, "terminal", 1, 140, 110)
			c.submit(full)
			c.opts.Refresh = true
			checkUpgradeReading(t, c.opts, "force", 1, 140, 110)
		})
	}
}

// A proxy may declare the same message ID itself. Only a successful
// response can protect its cache write when the session is replayed.
func TestClaudeProxyDeclaredMessagePriority(t *testing.T) {
	base := testutil.RecycledTempDir(t)
	for _, mode := range []string{"together", "session-first", "replaced", "separate", "missing-session", "legacy", "failed", "equal"} {
		t.Run(mode, func(t *testing.T) {
			c := newProxyImportCase(t, filepath.Join(base, mode))
			a := c.row("session:x", "proxy", "s|m", 100)
			x := c.row("session:x", "session_log", "s|m", 120)
			a.args[8] = 50
			switch mode {
			case "session-first", "replaced", "legacy":
				c.submit(c.source(x))
				if mode == "legacy" {
					c.changeFixture("UPDATE event_aliases SET identity_value='s|m|x'")
				}
			case "missing-session":
				a.args[11] = nil
				c.submit(c.source(a))
				c.submit(c.source(x))
			case "separate":
				c.submit(c.source(a))
			case "failed":
				a.args[10] = 503
				c.submit(c.source(a))
				c.submit(c.source(x))
				checkUpgradeReading(t, c.opts, "failed proxy", 1, 130, 100)
				return
			case "equal":
				a.args[8], a.args[12] = 0, x.args[12]
			}
			full := c.source(x, a)
			if mode == "replaced" {
				// CC Switch replaces the session row with the same request ID.
				full = c.source(a)
			}
			if mode != "separate" {
				c.submit(full)
			}
			c.submit(c.source(x))
			want := 180
			if mode == "equal" {
				want = 130
			}
			checkUpgradeReading(t, c.opts, "session replay", 1, want, 100)
			_, first := c.submit(full)
			p, second := c.submit(full)
			if p.WouldUpdate != 0 || p.WouldMerge != 0 || first.GenerationAfter != second.GenerationAfter {
				t.Fatalf("second import changed history: %+v", p)
			}
			checkUpgradeReading(t, c.opts, "full", 1, want, 100)
			c.native("terminal", "s|m", "x", 120, 110)
			checkUpgradeReading(t, c.opts, "native", 1, 140, 110)
			c.submit(full)
			c.opts.Refresh = true
			checkUpgradeReading(t, c.opts, "force", 1, 140, 110)
		})
	}
}

// A matching fingerprint cannot claim the alias already supplied by a
// different successful proxy in this same snapshot.
func TestClaudeProxyDeclaredMessageAmongPeers(t *testing.T) {
	base := testutil.RecycledTempDir(t)
	for _, mode := range []string{"plain-first", "declared-first", "session-first", "plain-stored", "declared-stored"} {
		t.Run(mode, func(t *testing.T) {
			c := newProxyImportCase(t, filepath.Join(base, mode))
			a := c.row("a", "proxy", "s|m", 100)
			b := c.row("session:x", "proxy", "s|m", 110)
			b.args[8] = 50
			x := c.row("session:x", "session_log", "s|m", 120)
			switch mode {
			case "session-first":
				c.submit(c.source(x))
			case "plain-stored":
				c.submit(c.source(a))
			case "declared-stored":
				c.submit(c.source(b))
			case "declared-first":
				a, b = b, a
			}
			full := c.source(a, b, x)
			if mode == "session-first" {
				c.confirmIndependentPeer(full)
			} else {
				c.submit(full)
			}
			checkUpgradeReading(t, c.opts, "complete", 2, 310, 200)
			c.owner("s|m", "x", "session:x")
			c.submit(c.source(x))
			c.submit(c.source(x, b, a))
			checkUpgradeReading(t, c.opts, "reverse", 2, 310, 200)
			c.native("terminal", "s|m", "x", 120, 110)
			checkUpgradeReading(t, c.opts, "native", 2, 270, 210)
			c.submit(full)
			c.opts.Refresh = true
			checkUpgradeReading(t, c.opts, "force", 2, 270, 210)
		})
	}
}

// The peer lacks a message ID and its four buckets equal the stored
// session's. The default must still require explicit overlap consent.
func (c *proxyImportCase) confirmIndependentPeer(full string) {
	c.t.Helper()
	im, db := portOverlapImporter(c.t, c.opts.DataDir)
	defer db.Close()
	p := portOverlapPreview(c.t, im, full, "Asia/Shanghai")
	if p.WouldOverlap != 1 || p.WouldUpdate != 1 || p.WouldInsert != 0 {
		c.t.Fatalf("expected one overlap and one update: %+v", p)
	}
	if _, err := im.Commit(c.t.Context(), p.PlanID, history.KeepExisting, false); err == nil || !strings.Contains(err.Error(), "重叠候选") {
		c.t.Fatalf("expected explicit consent for the peer, got %v", err)
	}
	retry := portOverlapPreview(c.t, im, full, "Asia/Shanghai")
	if retry.HistoryGeneration != p.HistoryGeneration || retry.WouldOverlap != 1 {
		c.t.Fatal("rejected import changed the history or its classification")
	}
	r, err := im.Commit(c.t.Context(), retry.PlanID, history.KeepExisting, true)
	if err != nil || r.RequestsOverlap != 1 || r.RequestsInserted != 1 || r.RequestsUpdated != 1 || r.NetNewTokens.Total().String() != "130" {
		c.t.Fatalf("confirmed peer: %+v, %v", r, err)
	}
}

// A session or native observation can own the primary event key before
// the proxy appears. Reassignment must move the donor's original CCS
// receipt as well as its alias, without moving an unrelated origin.
func TestClaudeProxySessionBeforePartialAllocation(t *testing.T) {
	base := testutil.RecycledTempDir(t)
	for _, mode := range []string{"session", "merged", "two-sessions", "session-native", "native-first", "native-merged", "multi-first", "multi-later"} {
		t.Run(mode, func(t *testing.T) {
			c := newProxyImportCase(t, filepath.Join(base, mode))
			s := "s|v"
			a, b := c.row("a", "proxy", s, 100), c.row("b", "proxy", s, 650)
			x, y := c.row("session:x", "session_log", s, 0), c.row("session:y", "session_log", s, 550)
			a.args[8], b.args[8] = 50, 10
			if strings.HasPrefix(mode, "native-") {
				c.native("y", s, "y", 550, 120)
				checkUpgradeReading(t, c.opts, "native", 1, 150, 120)
			}
			if mode == "two-sessions" {
				c.submit(c.source(x, y))
			} else if mode != "native-first" && mode != "multi-later" {
				c.submit(c.source(y))
			}
			if strings.HasSuffix(mode, "merged") {
				c.submit(c.source(a, b))
			}
			switch mode {
			case "multi-first":
				c.submit(c.source(a, y))
				c.submit(c.source(a, x, y))
			case "multi-later":
				c.submit(c.source(a, x, y))
				c.submit(c.source(x))
				c.submit(c.source(y))
			default:
				c.submit(c.source(a, b, y))
			}
			c.owner(s, "y", "a")
			if mode == "session-native" {
				c.native("y", s, "y", 550, 120)
				checkUpgradeReading(t, c.opts, "promoted", 2, 290, 220)
			}
			if strings.Contains(mode, "native") {
				changed := c.row("a", "proxy", s, 100)
				changed.args[8] = 1000
				// Replaying a partial snapshot cannot replace the original proof.
				c.submit(c.source(changed, b, y))
				c.expectIdentityConflict(c.source(changed, b, x, y))
			}
			full := c.source(b, a, y, x)
			p, first := c.submit(full)
			c.owner(s, "x", "a")
			c.owner(s, "y", "b")
			if mode == "multi-later" {
				c.submit(c.source(x))
			}
			if strings.Contains(mode, "native") && (p.WouldCorrect != 2 || p.WouldIncreaseTokens.CacheWrite.String() != "40") {
				t.Fatalf("missing restored cache write: %+v", p)
			}
			_, repeated := c.submit(full)
			if repeated.GenerationAfter != first.GenerationAfter {
				t.Fatal("full snapshot did not converge in one pass")
			}
			c.submit(c.source(y))
			editPositionFixture(t, c.opts.DataDir, func(db *sql.DB) {
				var owner string
				err := db.QueryRow(`SELECT p.origin_key FROM event_origins s JOIN event_origins p USING(event_id)
					WHERE s.origin_key='ccs|claude|session_log|session:y' AND p.origin_key GLOB 'ccs|claude|proxy|*'`).Scan(&owner)
				if err != nil || owner != "ccs|claude|proxy|b" {
					t.Fatalf("wrong session origin on %q: %v", owner, err)
				}
			})
			c.native("x", s, "x", 0, 110)
			c.native("y", s, "y", 550, 120)
			checkUpgradeReading(t, c.opts, "normal", 2, 290, 230)
			c.opts.Refresh = true
			checkUpgradeReading(t, c.opts, "force", 2, 290, 230)
		})
	}
}
