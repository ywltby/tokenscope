package integration_test

import (
	"database/sql"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/ccsimport"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestClaudeLegacyProxyAlias(t *testing.T) {
	base := testutil.RecycledTempDir(t)
	at := time.Date(2026, 7, 17, 8, 0, 5, 0, time.UTC)
	const raw = "claude-opus-5-5"
	for _, tc := range []struct {
		name, proxySession string
		sibling            string
		otherInput         int
		offset             time.Duration
		stream, reimport   bool
	}{
		{name: "donated"},
		{name: "same-session", proxySession: "s"},
		{name: "reimport-first", reimport: true},
		{name: "offset", offset: time.Second},
		{name: "offset-reimport", offset: -600 * time.Second, reimport: true},
		{name: "window", offset: 600 * time.Second},
		{name: "uppercase"},
		{name: "stream", stream: true},
		{name: "stream-reimport", stream: true, reimport: true},
		{name: "stream-doubled", stream: true},
		{name: "alternate-only"},
		{name: "late-same"},
		{name: "late-stream", stream: true},
		{name: "late-empty"},
		{name: "late-representative", sibling: "z"},
		{name: "late-sibling", sibling: "a"},
		{name: "late-sibling-stream", sibling: "a", stream: true},
		{name: "late-sibling-empty", sibling: "a"},
		{name: "late-missing-origin", sibling: "a"},
		{name: "late-missing-proof", sibling: "a"},
		{name: "alternate-reimport", reimport: true},
		{name: "mixed"},
		{name: "already-doubled"},
		{name: "other-split", proxySession: "s", otherInput: 100},
		{name: "other-usage", otherInput: 101},
		{name: "ambiguous"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(base, tc.name)
			o := claudeWinnerOptions(t, root, "owned")
			proxyModel := raw
			if tc.name == "uppercase" {
				proxyModel = strings.ToUpper(raw)
			}
			late := strings.HasPrefix(tc.name, "late-")
			sid, msg := "s", "msg|2"
			if late {
				sid, msg = "s|msg", "2"
			}
			source := portActualCCS(t, root,
				portOverlapSession("session:"+msg, "claude", raw, "session_log", sid, at, 100, 30),
				portOverlapSession("proxy-a", "claude", proxyModel, "proxy", tc.proxySession, at.Add(tc.offset), 100, 30))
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
			pair := model.IdentityPair(sid, msg)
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
			if tc.reimport {
				importCCS(0)
			}
			path := filepath.Join(root, "logs", "projects", "p", "s.jsonl")
			ambiguous := tc.name == "ambiguous" || tc.name == "alternate-only" || late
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
				wantWarnings := ambiguous && tc.name == "ambiguous"
				var pending uint64
				if ambiguous && (tc.name == "alternate-only" || late) {
					pending = 1
				}
				if r.Totals.Requests != want || r.Totals.Tokens.Total().String() != tokens ||
					(len(r.Warnings) != 0) != wantWarnings || r.AmbiguousClaudeProxies != pending {
					t.Fatalf("requests=%d tokens=%s warnings=%v pending=%d", r.Totals.Requests, r.Totals.Tokens.Total(), r.Warnings, r.AmbiguousClaudeProxies)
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
			} else if ambiguous && !late {
				extra = portReviewClaudeLine("s|msg", "2", at.Format(time.RFC3339), raw, 100, 30)
			}
			body := extra + portReviewClaudeLine(sid, msg, at.Format(time.RFC3339), raw, 100, 30)
			if tc.stream {
				body += portReviewClaudeLine(sid, msg, at.Add(time.Second).Format(time.RFC3339), raw, 120, 30)
				tokens = "150"
			}
			if strings.HasPrefix(tc.name, "alternate-") {
				body = portReviewClaudeLine("s|msg", "2", at.Format(time.RFC3339), raw, 100, 30)
				requests, tokens = 2, "260"
			}
			copyPath := filepath.Join(filepath.Dir(path), "copy.jsonl")
			var copyBody string
			if tc.sibling != "" {
				shared := func(session string) string {
					line := func(uuid string, when time.Time, input int) string {
						rawLine := portReviewClaudeLine(session, msg, when.Format(time.RFC3339), raw, input, 30)
						return strings.Replace(rawLine, "{", `{"requestId":"req","uuid":"`+uuid+`",`, 1)
					}
					lines := line("u1", at, 100)
					if tc.stream {
						lines += line("u2", at.Add(time.Second), 120)
					}
					return lines
				}
				body, copyBody = shared(sid), shared(tc.sibling)
				portWrite(t, copyPath, copyBody)
			}
			portWrite(t, path, body)
			if late {
				before := "260"
				if tc.stream {
					before = "280"
				}
				check(2, before)
				if strings.HasPrefix(tc.name, "late-missing-") {
					editPositionFixture(t, o.DataDir, func(db *sql.DB) {
						var res sql.Result
						var err error
						if tc.name == "late-missing-origin" {
							res, err = db.Exec("DELETE FROM event_origins WHERE origin_kind='native_file' AND instr(origin_key,?)>0", path)
						} else {
							res, err = db.Exec("DELETE FROM event_aliases WHERE identity_scheme='claude-copy'")
						}
						if err != nil {
							t.Fatal(err)
						}
						if n, err := res.RowsAffected(); err != nil || n != 1 {
							t.Fatalf("removed %d links: %v", n, err)
						}
					})
					_, err := im.Preview(t.Context(), source, ccsimport.PreviewOptions{SourceDayTimezone: "Asia/Shanghai", MaxSourceBytes: 2 << 20})
					if err == nil || !strings.Contains(err.Error(), "身份冲突") {
						t.Fatalf("unproven merge: %v", err)
					}
					return
				}
				if strings.HasSuffix(tc.name, "-empty") {
					portWrite(t, path, "{}\n")
					if copyBody != "" {
						portWrite(t, copyPath, "{}\n")
					}
					check(2, before)
				}
				importCCS(0)
				ambiguous = false
				check(1, tokens)
				importCCS(0)
				portWrite(t, path, body)
				if copyBody != "" {
					portWrite(t, copyPath, copyBody)
				}
			}
			if tc.name == "already-doubled" || tc.name == "stream-doubled" {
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
				if tc.stream {
					check(2, "280")
				} else {
					check(2, "260")
				}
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
				if ambiguous || tc.name == "alternate-reimport" {
					want := "s|msg|2"
					if tc.reimport {
						want = pair
					}
					err := db.QueryRow(`SELECT count(*),a.identity_value FROM event_aliases a
						JOIN event_origins c ON c.event_id=a.event_id AND c.origin_kind='ccs_request'
						WHERE a.identity_scheme='claude-message'`).Scan(&n, &alias)
					if err != nil || n != 1 || alias != want {
						t.Fatalf("ambiguous alias changed: %q err=%v", alias, err)
					}
					return
				}
				var sources int
				err := db.QueryRow(`SELECT count(DISTINCT a.identity_value), max(CASE WHEN a.identity_value=? THEN a.identity_value ELSE '' END), count(DISTINCT f.origin_key) FROM event_aliases a
					JOIN event_origins c ON a.event_id=c.event_id AND c.origin_kind='ccs_request'
					JOIN event_origins f ON a.event_id=f.event_id AND f.origin_kind='native_file'
					WHERE a.identity_scheme='claude-message'`, pair).Scan(&n, &alias, &sources)
				wantSources := 1
				if tc.stream {
					wantSources = 2
				}
				wantAliases := 1
				if tc.sibling != "" {
					wantAliases = 2
					wantSources *= 2
				}
				if err != nil || n != wantAliases || alias != pair || sources != wantSources {
					t.Fatalf("shared aliases=%d value=%q sources=%d err=%v", n, alias, sources, err)
				}
			})
			if tc.name == "alternate-only" {
				portWrite(t, path, "{}\n")
				check(2, "260")
				importCCS(0)
				ambiguous = false
				check(2, "260")
				portWrite(t, path, body)
				check(2, "260")
			}
		})
	}
}
