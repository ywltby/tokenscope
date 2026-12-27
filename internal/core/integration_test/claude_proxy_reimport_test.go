package integration_test

import (
	"database/sql"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/ccsimport"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/testutil"
)

const proxyTestModel = "claude-opus-5-5"

type proxyImportCase struct {
	t    *testing.T
	root string
	at   time.Time
	opts report.SummaryOptions
}

func newProxyImportCase(t *testing.T, root string) *proxyImportCase {
	if err := os.MkdirAll(filepath.Join(root, "logs", "p"), 0700); err != nil {
		t.Fatal(err)
	}
	return &proxyImportCase{t, root, time.Date(2026, 7, 17, 8, 0, 5, 0, time.UTC), claudeWinnerOptions(t, root, "owned")}
}

func (c *proxyImportCase) row(id, kind, session string, offset int) portOverlapSQL {
	r := portOverlapSession(id, "claude", proxyTestModel, kind, session, c.at.Add(time.Duration(offset)*time.Second), 100, 30)
	if session == "" {
		r.args[11] = nil
	}
	return r
}

func (c *proxyImportCase) source(rows ...portOverlapSQL) string {
	c.t.Helper()
	dir, err := os.MkdirTemp(c.root, "ccs-")
	if err != nil {
		c.t.Fatal(err)
	}
	return portActualCCS(c.t, dir, rows...)
}

func (c *proxyImportCase) submit(path string) (ccsimport.ImportPreview, ccsimport.ImportReport) {
	c.t.Helper()
	im, db := portOverlapImporter(c.t, c.opts.DataDir)
	defer db.Close()
	p := portOverlapPreview(c.t, im, path, "Asia/Shanghai")
	r, err := im.Commit(c.t.Context(), p.PlanID, history.KeepExisting, false)
	if err != nil {
		c.t.Fatal(err)
	}
	if p.WouldMerge != r.RequestsMerged || p.WouldRemoveTokens.Total().Cmp(r.RemovedTokens.Total()) != 0 ||
		p.WouldCorrect != r.RequestsCorrected || !reflect.DeepEqual(p.WouldIncreaseTokens, r.IncreasedTokens) || !reflect.DeepEqual(p.WouldDecreaseTokens, r.DecreasedTokens) ||
		p.WouldInsert != r.RequestsInserted || p.WouldUpdate != r.RequestsUpdated || p.WouldUnchanged != r.RequestsUnchanged ||
		p.WouldStale != r.RequestsStale || p.WouldConflict != r.RequestsConflicted || p.NetNewTokens.Total().Cmp(r.NetNewTokens.Total()) != 0 {
		c.t.Fatalf("preview and receipt differ: %+v %+v", p, r)
	}
	return p, r
}

func (c *proxyImportCase) native(file, session, id string, offset, final int) string {
	path := filepath.Join(c.root, "logs", "p", file+".jsonl")
	at := c.at.Add(time.Duration(offset) * time.Second)
	body := portReviewClaudeLine(session, id, at.Format(time.RFC3339), proxyTestModel, 100, 30)
	body += portReviewClaudeLine(session, id, at.Add(2*time.Second).Format(time.RFC3339), proxyTestModel, final, 30)
	portWrite(c.t, path, body)
	return path
}

func (c *proxyImportCase) owner(session, id, want string) {
	c.t.Helper()
	editPositionFixture(c.t, c.opts.DataDir, func(db *sql.DB) {
		var got string
		var count int
		err := db.QueryRow(`SELECT count(*),coalesce(min(o.origin_key),'') FROM event_aliases a JOIN event_origins o USING(event_id)
			WHERE a.identity_scheme='claude-message' AND a.identity_value IN (?,?) AND o.origin_kind='ccs_request'
			AND o.origin_key GLOB 'ccs|claude|proxy|*'`, model.IdentityPair(session, id), session+"|"+id).Scan(&count, &got)
		if err != nil || got != "ccs|claude|proxy|"+want || count != 1 {
			c.t.Fatalf("owner of (%q,%q) = %q (%d links), want %q: %v", session, id, got, count, want, err)
		}
	})
}

func TestClaudeReimportLegacyOwnerBeforeDistributing(t *testing.T) {
	base := testutil.RecycledTempDir(t)
	for _, tc := range []struct{ name, s, id, proxy string }{
		{"session", "s|m", "one", "s|m"}, {"message", "s", "one|part", "s"}, {"both", "s|m", "one|part", "s|m"}, {"missing-session", "s|m", "one", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newProxyImportCase(t, filepath.Join(base, tc.name))
			a, b := c.row("a", "proxy", tc.proxy, 100), c.row("b", "proxy", tc.proxy, 650)
			x, y := c.row("session:"+tc.id, "session_log", tc.s, 550), c.row("session:two", "session_log", tc.s, 1100)
			c.submit(c.source(a, b, x))
			editPositionFixture(t, c.opts.DataDir, func(db *sql.DB) {
				if _, err := db.Exec("UPDATE event_aliases SET identity_value=? WHERE identity_scheme='claude-message'", tc.s+"|"+tc.id); err != nil {
					t.Fatal(err)
				}
			})
			c.submit(c.source(b, a, x))
			c.owner(tc.s, tc.id, "a")
			c.native("one", tc.s, tc.id, 550, 110)
			checkUpgradeReading(t, c.opts, "one", 2, 270, 210)
			full := c.source(b, a, x, y)
			c.submit(full)
			c.native("two", tc.s, "two", 1100, 120)
			checkUpgradeReading(t, c.opts, "two", 2, 290, 230)
			c.submit(full)
			c.opts.Refresh = true
			checkUpgradeReading(t, c.opts, "force", 2, 290, 230)
			c.owner(tc.s, tc.id, "a")
			c.owner(tc.s, "two", "b")
		})
	}
}

func TestClaudeReimportRejectsUnprovenLegacyOwner(t *testing.T) {
	base := testutil.RecycledTempDir(t)
	for _, mode := range []string{"changed", "missing-origin", "extra-alias", "ambiguous-tuple"} {
		t.Run(mode, func(t *testing.T) {
			c := newProxyImportCase(t, filepath.Join(base, mode))
			const sid = "s|m"
			a, b := c.row("a", "proxy", "", 100), c.row("b", "proxy", "", 650)
			x := c.row("session:one", "session_log", sid, 550)
			c.submit(c.source(a, b, x))
			editPositionFixture(t, c.opts.DataDir, func(db *sql.DB) {
				if _, err := db.Exec("UPDATE event_aliases SET identity_value='s|m|one'"); err != nil {
					t.Fatal(err)
				}
				if mode == "missing-origin" {
					if _, err := db.Exec("DELETE FROM event_origins WHERE origin_key='ccs|claude|proxy|a'"); err != nil {
						t.Fatal(err)
					}
				}
				if mode == "extra-alias" {
					if _, err := db.Exec("INSERT INTO event_aliases(event_id,app,identity_scheme,identity_value,created_generation) SELECT event_id,app,identity_scheme,'u|another',created_generation FROM event_aliases"); err != nil {
						t.Fatal(err)
					}
				}
			})
			if mode == "changed" {
				a.args[12] = c.at.Add(101 * time.Second).Unix()
			}
			rows := []portOverlapSQL{b, a, x}
			if mode == "ambiguous-tuple" {
				rows = append(rows, c.row("session:m|one", "session_log", "s", 550))
			}
			im, db := portOverlapImporter(t, c.opts.DataDir)
			defer db.Close()
			if _, err := im.Preview(t.Context(), c.source(rows...), ccsimport.PreviewOptions{SourceDayTimezone: "Asia/Shanghai", MaxSourceBytes: 2 << 20}); err == nil || !strings.Contains(err.Error(), "身份冲突") {
				t.Fatalf("unverified alias: %v", err)
			}
		})
	}
}

func TestClaudeReimportPreviouslySplitSpelling(t *testing.T) {
	parallelPortFixture(t)
	base := testutil.RecycledTempDir(t)
	for _, mode := range []string{"ccs", "first", "both", "missing", "same-generation", "changed", "missing-position"} {
		t.Run(mode, func(t *testing.T) {
			c := newProxyImportCase(t, filepath.Join(base, mode))
			const sid = "s|m"
			a, b := c.row("a", "proxy", sid, 100), c.row("b", "proxy", sid, 650)
			x, y := c.row("session:one", "session_log", sid, 550), c.row("session:two", "session_log", sid, 1100)
			c.submit(c.source(a, b, x))
			// A held the concatenated spelling before an intermediate importer
			// gave the new spelling of the same message to B.
			editPositionFixture(t, c.opts.DataDir, func(db *sql.DB) {
				if _, err := db.Exec("UPDATE event_aliases SET identity_value='s|m|one'"); err != nil {
					t.Fatal(err)
				}
				generation := 1
				if mode == "same-generation" {
					generation = 0
				}
				if _, err := db.Exec("INSERT INTO event_aliases(event_id, app, identity_scheme, identity_value, created_generation) "+
					"SELECT id,app,'claude-message',?,? FROM usage_events WHERE event_key='ccs|claude|proxy|b'", model.IdentityPair(sid, "one"), generation); err != nil {
					t.Fatal(err)
				}
			})
			if mode != "ccs" {
				first := c.native("first", sid, "one", 550, 110)
				checkUpgradeReading(t, c.opts, "first", 2, 270, 210)
				if mode != "first" {
					second := c.native("second", sid, "two", 1100, 120)
					checkUpgradeReading(t, c.opts, "both", 3, 420, 330)
					if mode == "missing" {
						portWrite(t, first, "")
						portWrite(t, second, "")
					}
				}
			}
			if mode == "changed" {
				a.args[12] = c.at.Add(101 * time.Second).Unix()
			}
			if mode == "missing-position" {
				editPositionFixture(t, c.opts.DataDir, func(db *sql.DB) {
					if _, err := db.Exec("DELETE FROM event_origins WHERE origin_kind='native_file' AND event_id=(SELECT id FROM usage_events WHERE event_key='ccs|claude|proxy|b')"); err != nil {
						t.Fatal(err)
					}
				})
			}
			full := c.source(b, a, y, x)
			if mode == "same-generation" || mode == "changed" || mode == "missing-position" {
				im, db := portOverlapImporter(t, c.opts.DataDir)
				defer db.Close()
				if _, err := im.Preview(t.Context(), full, ccsimport.PreviewOptions{SourceDayTimezone: "Asia/Shanghai", MaxSourceBytes: 2 << 20}); err == nil || !strings.Contains(err.Error(), "身份冲突") {
					t.Fatalf("unverified split recovery: %v", err)
				}
				return
			}
			p, r := c.submit(full)
			var merged uint64
			if mode == "both" || mode == "missing" {
				merged = 1
			}
			if p.WouldMerge != merged || r.RequestsMerged != merged || p.WouldRemoveTokens.Total().Cmp(r.RemovedTokens.Total()) != 0 || merged == 1 && r.RemovedTokens.Total().String() != "130" {
				t.Fatalf("split reduction: %+v, %+v", p, r)
			}
			c.owner(sid, "one", "a")
			c.owner(sid, "two", "b")
			if mode != "missing" {
				c.native("first", sid, "one", 550, 110)
				c.native("second", sid, "two", 1100, 120)
			}
			checkUpgradeReading(t, c.opts, "repaired", 2, 290, 230)
			c.submit(full)
			c.opts.Refresh = true
			checkUpgradeReading(t, c.opts, "force", 2, 290, 230)
		})
	}
}

func TestClaudeReimportMultipleDonations(t *testing.T) {
	parallelPortFixture(t)
	base := testutil.RecycledTempDir(t)
	for _, mode := range []string{"old", "late", "old-then-late", "incremental", "mixed", "ambiguous", "incomplete", "changed"} {
		t.Run(mode, func(t *testing.T) {
			c := newProxyImportCase(t, filepath.Join(base, mode))
			const sid = "s|m"
			a, b := c.row("a", "proxy", sid, 100), c.row("b", "proxy", sid, 650)
			x, y := c.row("session:one", "session_log", sid, 0), c.row("session:two", "session_log", sid, 550)
			if mode == "mixed" {
				a.args[11], b.args[11], y.args[11] = nil, "u", "u"
			}
			if mode == "ambiguous" {
				b.args[12] = a.args[12]
			}
			wantBackups := 1
			switch mode {
			case "old-then-late":
				c.submit(c.source(a, x))
				editPositionFixture(t, c.opts.DataDir, func(db *sql.DB) {
					if _, err := db.Exec("UPDATE event_aliases SET identity_value='s|m|one'"); err != nil {
						t.Fatal(err)
					}
				})
				c.submit(c.source(a, x, y))
				wantBackups = 2
			case "late":
				c.submit(c.source(a, x, y))
			case "incremental":
				c.submit(c.source(a, x))
				c.submit(c.source(a, y))
			default:
				c.submit(c.source(a, b, x, y))
				// Old importers left both messages on the first compatible proxy.
				editPositionFixture(t, c.opts.DataDir, func(db *sql.DB) {
					if _, err := db.Exec("UPDATE event_aliases SET event_id=(SELECT id FROM usage_events WHERE event_key='ccs|claude|proxy|a')"); err != nil {
						t.Fatal(err)
					}
				})
			}
			if mode == "changed" {
				a.args[12] = c.at.Add(101 * time.Second).Unix()
			}
			rows := []portOverlapSQL{b, a, x, y}
			if mode == "incomplete" {
				rows = []portOverlapSQL{b, a, y}
			}
			full := c.source(rows...)
			before := func() { c.owner(sid, "one", "a"); c.owner(y.args[11].(string), "two", "a") }
			before()
			im, db := portOverlapImporter(t, c.opts.DataDir)
			p := portOverlapPreview(t, im, full, "Asia/Shanghai")
			before() // Preview is read-only.
			portOverlapCommit(t, im, p)
			db.Close()
			if mode == "ambiguous" || mode == "incomplete" || mode == "changed" {
				before()
				return
			}
			c.owner(sid, "one", "a")
			c.owner(y.args[11].(string), "two", "b")
			if files, err := filepath.Glob(filepath.Join(c.opts.DataDir, "history.db.correction-backup-*")); err != nil || len(files) != wantBackups {
				t.Fatalf("correction backups: %v, %v", files, err)
			}
			c.submit(full)
			c.native("one", sid, "one", 0, 110)
			c.native("two", y.args[11].(string), "two", 550, 120)
			checkUpgradeReading(t, c.opts, "regular", 2, 290, 230)
			c.submit(full)
			c.opts.Refresh = true
			checkUpgradeReading(t, c.opts, "force", 2, 290, 230)
		})
	}
}

func TestClaudeReimportLaterProxy(t *testing.T) {
	base := testutil.RecycledTempDir(t)
	for _, mode := range []string{"promoted", "independent", "independent-promoted"} {
		t.Run(mode, func(t *testing.T) {
			c := newProxyImportCase(t, filepath.Join(base, mode))
			a, b := c.row("a", "proxy", "s", 100), c.row("b", "proxy", "s", 650)
			d := c.row("c", "proxy", "s", 1200)
			x, y, z := c.row("session:x", "session_log", "s", 0), c.row("session:y", "session_log", "s", 550), c.row("session:z", "session_log", "s", 1100)
			second, third := "b", "c"
			if mode == "promoted" {
				c.submit(c.source(a, b, x, y, z))
			} else {
				// B was assigned in a different batch. C has the same time
				// as B, but only C can take y once B's owner is pinned.
				d.args[12] = b.args[12]
				c.submit(c.source(a, x, y))
				c.submit(c.source(b, z))
				second, third = "c", "b"
			}
			c.owner("s", "x", "a")
			c.owner("s", "y", "a")
			c.owner("s", "z", "b")
			if mode != "independent" {
				c.native("z", "s", "z", 1100, 130)
				checkUpgradeReading(t, c.opts, "before", 2, 290, 230)
			}
			full := c.source(b, d, a, z, y, x)
			p, _ := c.submit(full)
			if p.WouldInsert != 1 || p.WouldMerge != 0 || p.NetNewTokens.Total().String() != "130" {
				t.Fatalf("wrong new proxy count: %+v", p)
			}
			c.owner("s", "x", "a")
			c.owner("s", "y", second)
			c.owner("s", "z", third)
			c.native("x", "s", "x", 0, 110)
			c.native("y", "s", "y", 550, 120)
			c.native("z", "s", "z", 1100, 130)
			checkUpgradeReading(t, c.opts, "regular", 3, 450, 360)
			c.submit(full)
			c.opts.Refresh = true
			checkUpgradeReading(t, c.opts, "force", 3, 450, 360)
		})
	}
}

func TestClaudeReimportChainedDonations(t *testing.T) {
	parallelPortFixture(t)
	base := testutil.RecycledTempDir(t)
	for _, mode := range []string{"raw", "promoted", "missing-files", "later-batch", "bad-position", "incomplete", "abort"} {
		t.Run(mode, func(t *testing.T) {
			c := newProxyImportCase(t, filepath.Join(base, mode))
			a, b := c.row("a", "proxy", "s", 100), c.row("b", "proxy", "s", 650)
			d, e := c.row("c", "proxy", "s", 1200), c.row("d", "proxy", "s", 1750)
			x, y := c.row("session:x", "session_log", "s", 0), c.row("session:y", "session_log", "s", 550)
			z, w := c.row("session:z", "session_log", "s", 1100), c.row("session:w", "session_log", "s", 1650)
			c.submit(c.source(a, b, d, e, x, y, z, w))
			// The previous matcher left x and y on A, z on B, w on C and D empty.
			editPositionFixture(t, c.opts.DataDir, func(db *sql.DB) {
				if _, err := db.Exec(`UPDATE event_aliases SET event_id=(SELECT id FROM usage_events
					WHERE event_key='ccs|claude|proxy|'||CASE identity_value WHEN 's|z' THEN 'b' WHEN 's|w' THEN 'c' ELSE 'a' END)`); err != nil {
					t.Fatal(err)
				}
				if mode == "later-batch" {
					if _, err := db.Exec("UPDATE event_aliases SET created_generation=created_generation+1 WHERE identity_value='s|z'"); err != nil {
						t.Fatal(err)
					}
				}
			})
			if mode != "raw" {
				fz := c.native("z", "s", "z", 1100, 130)
				fw := c.native("w", "s", "w", 1650, 140)
				checkUpgradeReading(t, c.opts, "promoted", 4, 590, 470)
				if mode == "missing-files" {
					portWrite(t, fz, "")
					portWrite(t, fw, "")
				}
			}
			original := func() {
				c.owner("s", "x", "a")
				c.owner("s", "y", "a")
				c.owner("s", "z", "b")
				c.owner("s", "w", "c")
			}
			original()
			full := c.source(e, d, b, a, w, z, y, x)
			if mode == "incomplete" {
				full = c.source(a, b, d, e, x, y, w)
			}
			if mode == "bad-position" || mode == "abort" {
				editPositionFixture(t, c.opts.DataDir, func(db *sql.DB) {
					stmt := "UPDATE event_origins SET origin_key=origin_key||'?' WHERE origin_kind='native_file'"
					if mode == "abort" {
						stmt = "CREATE TRIGGER stop_move BEFORE UPDATE OF event_id ON event_origins WHEN OLD.origin_kind='native_file' BEGIN SELECT RAISE(ABORT,'stop-move'); END"
					}
					if _, err := db.Exec(stmt); err != nil {
						t.Fatal(err)
					}
				})
			}
			if mode == "abort" {
				im, db := portOverlapImporter(t, c.opts.DataDir)
				p := portOverlapPreview(t, im, full, "Asia/Shanghai")
				_, err := im.Commit(t.Context(), p.PlanID, history.KeepExisting, false)
				db.Close()
				if err == nil || !strings.Contains(err.Error(), "stop-move") {
					t.Fatalf("missing atomic rejection: %v", err)
				}
				original()
				checkUpgradeReading(t, c.opts, "rollback", 4, 590, 470)
				return
			}
			p, _ := c.submit(full)
			if p.WouldInsert != 0 || p.WouldMerge != 0 || !p.WouldRemoveTokens.Total().IsZero() {
				t.Fatalf("reassignment changed request count: %+v", p)
			}
			if mode == "later-batch" || mode == "incomplete" || mode == "bad-position" {
				original()
				return
			}
			c.owner("s", "x", "a")
			c.owner("s", "y", "b")
			c.owner("s", "z", "c")
			c.owner("s", "w", "d")
			if mode == "raw" {
				c.native("z", "s", "z", 1100, 130)
				c.native("w", "s", "w", 1650, 140)
			}
			c.native("x", "s", "x", 0, 110)
			c.native("y", "s", "y", 550, 120)
			checkUpgradeReading(t, c.opts, "regular", 4, 620, 500)
			c.submit(full)
			c.opts.Refresh = true
			checkUpgradeReading(t, c.opts, "force", 4, 620, 500)
			editPositionFixture(t, c.opts.DataDir, func(db *sql.DB) {
				var count int
				err := db.QueryRow(`SELECT count(*) FROM event_origins o JOIN history_meta m
					ON m.key='claude_winner_key:'||o.event_id AND m.value=o.origin_key
					WHERE o.origin_kind='native_file'`).Scan(&count)
				if err != nil || count != 4 {
					t.Fatalf("winner positions=%d: %v", count, err)
				}
			})
		})
	}
}

func TestClaudeReimportMovesCompleteGroupAtomically(t *testing.T) {
	base := testutil.RecycledTempDir(t)
	for _, mode := range []string{"complete", "abort", "changed-after-preview"} {
		t.Run(mode, func(t *testing.T) {
			c := newProxyImportCase(t, filepath.Join(base, mode))
			a, b, d := c.row("a", "proxy", "s", 550), c.row("b", "proxy", "s", 1100), c.row("c", "proxy", "s", 1650)
			x, y, z := c.row("session:x", "session_log", "s", 0), c.row("session:y", "session_log", "s", 550), c.row("session:z", "session_log", "s", 1100)
			c.submit(c.source(a, x, y, z))
			full := c.source(d, b, a, y, z, x)
			im, db := portOverlapImporter(t, c.opts.DataDir)
			p := portOverlapPreview(t, im, full, "Asia/Shanghai")
			if p.WouldInsert != 2 || p.WouldMerge != 0 || p.NetNewTokens.Total().String() != "260" {
				t.Fatalf("reassigning aliases must preserve existing requests: %+v", p)
			}
			if mode != "complete" {
				editPositionFixture(t, c.opts.DataDir, func(db *sql.DB) {
					stmt := "CREATE TRIGGER block_second BEFORE INSERT ON event_aliases WHEN NEW.identity_value='s|y' BEGIN SELECT RAISE(ABORT, 'abort-test'); END"
					if mode == "changed-after-preview" {
						stmt = "UPDATE event_aliases SET identity_value='s|other' WHERE identity_value='s|x'"
					}
					if _, err := db.Exec(stmt); err != nil {
						t.Fatal(err)
					}
				})
			}
			_, err := im.Commit(t.Context(), p.PlanID, history.KeepExisting, false)
			db.Close()
			if mode != "complete" {
				if err == nil || mode == "abort" && !strings.Contains(err.Error(), "abort-test") {
					t.Fatalf("missing atomic rejection: %v", err)
				}
				c.owner("s", "y", "a")
				c.owner("s", "z", "a")
				editPositionFixture(t, c.opts.DataDir, func(db *sql.DB) {
					var events, runs int
					if err := db.QueryRow("SELECT (SELECT COUNT(*) FROM usage_events), (SELECT COUNT(*) FROM import_runs)").Scan(&events, &runs); err != nil || events != 1 || runs != 1 {
						t.Fatalf("partial write: %d events, %d runs: %v", events, runs, err)
					}
				})
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			c.owner("s", "x", "a")
			c.owner("s", "y", "b")
			c.owner("s", "z", "c")
			c.native("x", "s", "x", 0, 110)
			c.native("y", "s", "y", 550, 120)
			c.native("z", "s", "z", 1100, 130)
			checkUpgradeReading(t, c.opts, "repaired", 3, 450, 360)
			c.submit(full)
			c.opts.Refresh = true
			checkUpgradeReading(t, c.opts, "repeated", 3, 450, 360)
		})
	}
}

func TestClaudeReimportSeparateSources(t *testing.T) {
	parallelPortFixture(t)
	base := testutil.RecycledTempDir(t)
	for _, mode := range []string{"proxy-first", "session-first", "stream", "stream-no-file", "stream-old", "stream-old-position", "stream-old-key", "donated", "changed-session", "missing-origin"} {
		t.Run(mode, func(t *testing.T) {
			c := newProxyImportCase(t, filepath.Join(base, mode))
			const sid = "s|m"
			a, x := c.row("a", "proxy", sid, 0), c.row("session:one", "session_log", sid, 0)
			full := c.source(a, x)
			want := 130
			if mode == "donated" {
				c.submit(full)
			} else {
				if mode == "proxy-first" {
					c.submit(c.source(a))
				}
				c.submit(c.source(x))
			}
			if strings.HasPrefix(mode, "stream") || mode == "donated" {
				want = 150
				path := c.native("one", sid, "one", 0, 120)
				checkUpgradeReading(t, c.opts, "stream", 1, 150, 120)
				editPositionFixture(t, c.opts.DataDir, func(db *sql.DB) {
					var count, saved int
					err := db.QueryRow(`SELECT count(*),count(m.value) FROM event_origins o LEFT JOIN history_meta m
						ON m.key='claude_winner_key:'||o.event_id AND m.value=o.origin_key
						WHERE o.origin_kind='native_file'`).Scan(&count, &saved)
					if err != nil || count != 2 || saved != 1 {
						t.Errorf("native origins=%d saved winners=%d err=%v", count, saved, err)
					}
				})
				if strings.HasPrefix(mode, "stream-old") {
					// Old CCS promotions persisted both source positions but no winner.
					editPositionFixture(t, c.opts.DataDir, func(db *sql.DB) {
						if _, err := db.Exec("DELETE FROM history_meta WHERE key GLOB 'claude_winner_key:*'"); err != nil {
							t.Fatal(err)
						}
					})
				}
				if mode == "stream-no-file" || strings.HasPrefix(mode, "stream-old") {
					portWrite(t, path, "")
				}
			}
			if mode != "proxy-first" && mode != "donated" {
				// A proxy alone may require explicit overlap confirmation.
				im, db := portOverlapImporter(t, c.opts.DataDir)
				p := portOverlapPreview(t, im, c.source(a), "Asia/Shanghai")
				portOverlapCommit(t, im, p)
				db.Close()
			}
			if mode == "changed-session" || mode == "missing-origin" || mode == "stream-old-position" || mode == "stream-old-key" {
				editPositionFixture(t, c.opts.DataDir, func(db *sql.DB) {
					stmt := map[string]string{
						"changed-session":     "UPDATE usage_events SET input_tokens='101' WHERE record_id='one'",
						"missing-origin":      "DELETE FROM event_origins WHERE origin_key='ccs|claude|session_log|session:one'",
						"stream-old-key":      "UPDATE event_origins SET origin_key='another-key' WHERE origin_key='ccs|claude|session_log|session:one'",
						"stream-old-position": "UPDATE event_origins SET origin_key=origin_key||'x' WHERE origin_kind='native_file' AND origin_key GLOB '*|0|*'",
					}[mode]
					if _, err := db.Exec(stmt); err != nil {
						t.Fatal(err)
					}
				})
				im, db := portOverlapImporter(t, c.opts.DataDir)
				defer db.Close()
				if _, err := im.Preview(t.Context(), full, ccsimport.PreviewOptions{SourceDayTimezone: "Asia/Shanghai", MaxSourceBytes: 2 << 20}); err == nil || !strings.Contains(err.Error(), "身份冲突") {
					t.Fatalf("unproven merge: %v", err)
				}
				return
			}
			c.submit(full)
			c.submit(full)
			checkUpgradeReading(t, c.opts, "reopen", 1, want, want-30)
			c.opts.Refresh = true
			checkUpgradeReading(t, c.opts, "force", 1, want, want-30)
			if mode != "donated" {
				editPositionFixture(t, c.opts.DataDir, func(db *sql.DB) {
					var owners, origins, runs int
					err := db.QueryRow(`SELECT count(DISTINCT event_id),count(*),count(DISTINCT import_run_id)
						FROM event_origins WHERE origin_kind='ccs_request'`).Scan(&owners, &origins, &runs)
					if err != nil || owners != 1 || origins != 2 || runs != 2 {
						t.Fatalf("audit owners=%d origins=%d runs=%d: %v", owners, origins, runs, err)
					}
				})
			}
		})
	}
}

func TestClaudeReimportMultipleMergeBuckets(t *testing.T) {
	c := newProxyImportCase(t, testutil.RecycledTempDir(t))
	var proxies, sessions []portOverlapSQL
	for i, s := range []string{"first", "second", "third"} {
		proxy := c.row(s, "proxy", s, i*1500)
		session := c.row("session:"+s, "session_log", s, i*1500)
		for _, r := range []portOverlapSQL{proxy, session} {
			r.args[5], r.args[7], r.args[8] = int64(math.MaxInt64), 7, 11
		}
		proxies = append(proxies, proxy)
		sessions = append(sessions, session)
	}
	c.submit(c.source(proxies...))
	c.submit(c.source(sessions...))
	full := c.source(append(sessions, proxies...)...)
	p, r := c.submit(full)
	if p.WouldMerge != 3 || r.RequestsMerged != 3 || r.RequestsInserted != 0 || !p.NetNewTokens.Total().IsZero() {
		t.Fatalf("wrong merge counts: %+v %+v", p, r)
	}
	for _, removed := range []model.BigTokenCounts{p.WouldRemoveTokens, r.RemovedTokens} {
		if removed.Input.String() != "27670116110564327421" || removed.Output.String() != "90" || removed.CacheRead.String() != "21" || removed.CacheWrite.String() != "33" {
			t.Fatalf("wrong history reduction: %+v", removed)
		}
	}
	if _, again := c.submit(full); again.RequestsMerged != 0 || !again.RemovedTokens.Total().IsZero() {
		t.Fatalf("repeat counted prior removals: %+v", again)
	}
}

func TestClaudeReimportMergeDisclosure(t *testing.T) {
	c := newProxyImportCase(t, testutil.RecycledTempDir(t))
	a, x := c.row("a", "proxy", "s", 0), c.row("session:one", "session_log", "s", 0)
	c.submit(c.source(a))
	c.native("one", "s", "one", 0, 120)
	checkUpgradeReading(t, c.opts, "before", 2, 280, 220)
	full := c.source(a, x)
	for _, want := range []uint64{1, 0} {
		p, r := c.submit(full)
		if p.WouldInsert != 0 || r.RequestsInserted != 0 || !p.NetNewTokens.Total().IsZero() || !r.NetNewTokens.Total().IsZero() {
			t.Fatalf("merge counted as insertion: %+v %+v", p, r)
		}
		for _, tc := range []struct {
			result        any
			count, tokens string
		}{
			{p, "would_merge", "would_remove_tokens"}, {r, "requests_merged", "removed_tokens"},
		} {
			b, err := json.Marshal(tc.result)
			if err != nil {
				t.Fatal(err)
			}
			var body map[string]json.RawMessage
			if err := json.Unmarshal(b, &body); err != nil {
				t.Fatal(err)
			}
			var count uint64
			var tokens model.BigTokenCounts
			if json.Unmarshal(body[tc.count], &count) != nil || json.Unmarshal(body[tc.tokens], &tokens) != nil ||
				count != want || tokens.Total().String() != map[uint64]string{1: "130", 0: "0"}[want] {
				t.Errorf("missing or wrong merge disclosure (%s): %s, %s", tc.count, body[tc.count], body[tc.tokens])
			}
		}
		checkUpgradeReading(t, c.opts, "after", 1, 150, 120)
	}
}
