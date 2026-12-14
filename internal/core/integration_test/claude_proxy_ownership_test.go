package integration_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestClaudeProxyOwnership(t *testing.T) {
	base := testutil.RecycledTempDir(t)
	for _, mode := range []string{"new-first", "omitted", "completed", "late-native", "cold", "cold-reverse", "legacy", "legacy-native-first", "record", "record-only", "mixed"} {
		t.Run(mode, func(t *testing.T) {
			root := filepath.Join(base, mode)
			o := claudeWinnerOptions(t, root, "owned")
			at := time.Date(2026, 7, 17, 8, 0, 5, 0, time.UTC)
			const raw = "claude-opus-5-5"
			const sid = "s|part"
			req := func(id, kind, session string) portOverlapSQL {
				return portOverlapSession(id, "claude", raw, kind, session, at, 100, 30)
			}
			a, b, d := req("a", "proxy", sid), req("b", "proxy", "x"), req("session:two", "session_log", sid)
			submit := func(want uint64, rows ...portOverlapSQL) {
				t.Helper()
				// Keep each snapshot separate under the suite's recycled root.
				dir, err := os.MkdirTemp(root, "ccs-")
				if err != nil {
					t.Fatal(err)
				}
				path := portActualCCS(t, dir, rows...)
				im, _ := portOverlapImporter(t, o.DataDir)
				p := portOverlapPreview(t, im, path, "Asia/Shanghai")
				r := portOverlapCommit(t, im, p)
				var skipped uint64
				for _, row := range rows {
					if row.args[13] == "session_log" {
						skipped++
					}
				}
				if r.RequestsInserted != want || p.RequestsSkippedDuplicateOfProxy != skipped {
					t.Fatalf("inserted=%d skipped=%d", r.RequestsInserted, p.RequestsSkippedDuplicateOfProxy)
				}
			}
			native := func(session, id string, input int) {
				body := portReviewClaudeLine(session, id, at.Format(time.RFC3339), raw, 100, 30)
				body += portReviewClaudeLine(session, id, at.Add(time.Second).Format(time.RFC3339), raw, input, 30)
				portWrite(t, filepath.Join(root, "logs", "p", id+".jsonl"), body)
			}
			want, total := 2, 280
			switch mode {
			case "cold", "cold-reverse":
				b.args[11] = nil
				one := req("session:one", "session_log", "z")
				if mode == "cold" {
					submit(2, b, a, one, d)
				} else {
					submit(2, b, a, d, one)
				}
				native("z", "one", 110)
				native(sid, "two", 120)
				total = 290
			case "new-first", "omitted":
				submit(1, a, d)
				native(sid, "two", 120)
				upgradeReading(t, o, "initial", 1, 150)
				b.args[11] = sid
				if mode == "omitted" {
					submit(1, b, d)
				} else {
					submit(1, b, a, d)
				}
				submit(0, b, a, d)
			case "completed", "late-native":
				b.args[11] = nil
				submit(1, b, req("session:one", "session_log", "z"))
				if mode == "completed" {
					native("z", "one", 110)
					upgradeReading(t, o, "initial", 1, 140)
				}
				submit(1, b, a, d)
				if mode == "late-native" {
					native("z", "one", 110)
				}
				native(sid, "two", 120)
				total = 290
			default:
				legacy := mode == "legacy" || mode == "legacy-native-first"
				if legacy {
					submit(2, b, a, d)
				} else {
					submit(1, a, d)
				}
				editPositionFixture(t, o.DataDir, func(db *sql.DB) {
					var err error
					switch mode {
					case "legacy", "legacy-native-first":
						_, err = db.Exec("UPDATE event_aliases SET event_id=(SELECT id FROM usage_events WHERE session_id='x')")
					case "mixed":
						_, err = db.Exec("INSERT INTO event_aliases(event_id,app,identity_scheme,identity_value) SELECT event_id,app,identity_scheme,'x|other' FROM event_aliases")
						want, total = 1, 150
					default:
						_, err = db.Exec("UPDATE usage_events SET record_id='one',event_key='ccs|claude|proxy|session:one'; UPDATE event_origins SET origin_key='ccs|claude|proxy|session:one'")
						if err == nil && mode == "record-only" {
							_, err = db.Exec("UPDATE usage_events SET session_id=NULL")
						}
						if err == nil && mode == "record" {
							_, err = db.Exec("INSERT INTO event_aliases(event_id,app,identity_scheme,identity_value) SELECT event_id,app,identity_scheme,? FROM event_aliases", model.IdentityPair(sid, "one"))
						}
					}
					if err != nil {
						t.Fatal(err)
					}
				})
				if mode == "legacy" {
					submit(0, b, a, d)
				}
				native(sid, "two", 120)
				if legacy {
					readUpgradeSummary(t, o, "native")
					submit(0, b, a, d)
					submit(0, b, a, d)
				}
			}
			checkUpgradeReading(t, o, "reopen", want, total, total-30*want)
			o.Refresh = true
			checkUpgradeReading(t, o, "force", want, total, total-30*want)
			if mode != "record" && mode != "record-only" {
				editPositionFixture(t, o.DataDir, func(db *sql.DB) {
					var owner string
					err := db.QueryRow(`SELECT group_concat(origin_key) FROM event_origins JOIN event_aliases USING(event_id)
						WHERE origin_kind='ccs_request' AND identity_scheme='claude-message' AND identity_value=?`, model.IdentityPair(sid, "two")).Scan(&owner)
					if err != nil || owner != "ccs|claude|proxy|a" {
						t.Fatalf("donor owner=%q err=%v", owner, err)
					}
				})
			}
		})
	}
}
