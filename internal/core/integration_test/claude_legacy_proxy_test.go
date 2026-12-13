package integration_test

import (
	"database/sql"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestClaudeLegacyProxyAlias(t *testing.T) {
	base := testutil.RecycledTempDir(t)
	at := time.Date(2026, 7, 17, 8, 0, 5, 0, time.UTC)
	const raw = "claude-opus-5-5"
	for _, tc := range []struct {
		name, proxySession string
		otherInput         int
	}{
		{name: "donated"},
		{name: "same-session", proxySession: "s"},
		{name: "reimport-first"},
		{name: "mixed"},
		{name: "already-doubled"},
		{name: "other-split", proxySession: "s", otherInput: 100},
		{name: "other-usage", otherInput: 101},
		{name: "ambiguous"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(base, tc.name)
			o := claudeWinnerOptions(t, root, "owned")
			source := portActualCCS(t, root,
				portOverlapSession("session:msg|2", "claude", raw, "session_log", "s", at, 100, 30),
				portOverlapSession("proxy-a", "claude", raw, "proxy", tc.proxySession, at, 100, 30))
			im, _ := portOverlapImporter(t, o.DataDir)
			importCCS := func(want uint64) {
				t.Helper()
				p := portOverlapPreview(t, im, source, "Asia/Shanghai")
				r := portOverlapCommit(t, im, p)
				if p.RequestsSkippedDuplicateOfProxy != 1 || r.RequestsInserted != want {
					t.Fatalf("skipped=%d inserted=%d", p.RequestsSkippedDuplicateOfProxy, r.RequestsInserted)
				}
			}
			importCCS(1)
			// 4133735 kept only the proxy and the donated, unescaped alias.
			pair := model.IdentityPair("s", "msg|2")
			editPositionFixture(t, o.DataDir, func(db *sql.DB) {
				seed := "UPDATE event_aliases SET identity_value='s|msg|2' WHERE identity_scheme='claude-message' AND identity_value=?"
				if tc.name == "mixed" {
					// A reimport on 18ca626 left both spellings on the proxy.
					seed = `INSERT INTO event_aliases(event_id,app,identity_scheme,identity_value,created_generation)
						SELECT event_id,app,identity_scheme,'s|msg|2',created_generation FROM event_aliases
						WHERE identity_scheme='claude-message' AND identity_value=?`
				}
				res, err := db.Exec(seed, pair)
				if err != nil {
					t.Fatal(err)
				}
				if n, err := res.RowsAffected(); err != nil || n != 1 {
					t.Fatalf("seeded %d aliases: %v", n, err)
				}
			})
			if tc.name == "reimport-first" {
				importCCS(0)
			}
			path := filepath.Join(root, "logs", "projects", "p", "s.jsonl")
			ambiguous := tc.name == "ambiguous"
			check := func(want uint64, tokens string) {
				t.Helper()
				s := portService(t)
				r, err := s.Summary(t.Context(), o)
				if err != nil {
					t.Fatal(err)
				}
				s.Release(r.QueryID)
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				if r.Totals.Requests != want || r.Totals.Tokens.Total().String() != tokens || (len(r.Warnings) != 0) != ambiguous {
					t.Fatalf("requests=%d tokens=%s warnings=%v", r.Totals.Requests, r.Totals.Tokens.Total(), r.Warnings)
				}
			}
			var extra string
			var requests uint64 = 1
			tokens := "130"
			if tc.otherInput != 0 {
				tokens = strconv.Itoa(130 + tc.otherInput + 30)
				extra = portReviewClaudeLine("s|msg", "2", at.Format(time.RFC3339), raw, tc.otherInput, 30)
				portWrite(t, path, extra)
				requests = 2
				check(requests, tokens)
			} else if ambiguous {
				extra = portReviewClaudeLine("s|msg", "2", at.Format(time.RFC3339), raw, 100, 30)
			}
			body := extra + portReviewClaudeLine("s", "msg|2", at.Format(time.RFC3339), raw, 100, 30)
			portWrite(t, path, body)
			if tc.name == "already-doubled" {
				// Simulate 18ca626 missing the proxy and writing a second
				// fact with its own native source and canonical alias.
				rename := func(from, to string) {
					editPositionFixture(t, o.DataDir, func(db *sql.DB) {
						res, err := db.Exec("UPDATE event_aliases SET identity_value=? WHERE identity_scheme='claude-message' AND identity_value=?", to, from)
						if err != nil {
							t.Fatal(err)
						}
						if n, err := res.RowsAffected(); err != nil || n != 1 {
							t.Fatalf("renamed %d aliases: %v", n, err)
						}
					})
				}
				rename("s|msg|2", "hidden")
				check(2, "260")
				rename("hidden", "s|msg|2")
				portWrite(t, path, body+"{}\n")
			}
			check(requests, tokens)
			check(requests, tokens)
			o.Refresh = true
			check(requests, tokens)
			editPositionFixture(t, o.DataDir, func(db *sql.DB) {
				var alias string
				var n int
				if ambiguous {
					err := db.QueryRow("SELECT identity_value FROM event_aliases WHERE identity_scheme='claude-message'").Scan(&alias)
					if err != nil || alias != "s|msg|2" {
						t.Fatalf("ambiguous alias changed: %q err=%v", alias, err)
					}
					return
				}
				err := db.QueryRow(`SELECT count(*), a.identity_value FROM event_aliases a
					JOIN event_origins c ON a.event_id=c.event_id AND c.origin_kind='ccs_request'
					JOIN event_origins f ON a.event_id=f.event_id AND f.origin_kind='native_file'
					WHERE a.identity_scheme='claude-message'`).Scan(&n, &alias)
				if err != nil || n != 1 || alias != pair {
					t.Fatalf("shared aliases=%d value=%q err=%v", n, alias, err)
				}
			})
		})
	}
}
