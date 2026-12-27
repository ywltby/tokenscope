package integration_test

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/ccsimport"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func upgradeReading(t *testing.T, o report.SummaryOptions, phase string, requests, total int) {
	t.Helper()
	output := requests
	if requests == 1 {
		output = 30
	}
	checkUpgradeReading(t, o, phase, requests, total, total-output)
}

func checkUpgradeReading(t *testing.T, o report.SummaryOptions, phase string, requests, total, input int) {
	t.Helper()
	r := readUpgradeSummary(t, o, phase)
	if requests == 0 {
		return
	}
	if r.Totals.Requests != uint64(requests) || r.Totals.Tokens.Total().String() != strconv.Itoa(total) || r.Totals.Tokens.Input.String() != strconv.Itoa(input) || r.AmbiguousClaudeProxies != 0 || len(r.Warnings) != 0 {
		t.Fatalf("%s: requests=%d tokens=%s input=%s pending=%d warnings=%v", phase, r.Totals.Requests, r.Totals.Tokens.Total(), r.Totals.Tokens.Input, r.AmbiguousClaudeProxies, r.Warnings)
	}
}

func readUpgradeSummary(t *testing.T, o report.SummaryOptions, phase string) report.SummaryReport {
	t.Helper()
	s := portService(t)
	r, err := s.Summary(t.Context(), o)
	if err != nil {
		t.Fatalf("%s: %v", phase, err)
	}
	s.Release(r.QueryID)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestLegacyUpgradeCCS(t *testing.T) {
	parallelPortFixture(t)
	base := testutil.RecycledTempDir(t)
	for _, mode := range []string{
		"same-later", "same-before", "same-stream", "sibling-three", "sibling-three-stream", "sibling-paged", "sibling-paged-stream",
		"sibling-staged", "sibling-staged-stream", "sibling-dup", "sibling-dup-stream", "single-sid-tail-stream", "sibling-sid-tail-stream",
		"sibling-sid-stream", "sibling-sid", "representative-sid-tail-stream", "sibling-blank-tail-stream", "single-blank-tail-stream",
		"sibling-sid-first-tail-stream", "sibling-blank-first-tail-stream", "sibling-mismatch-tail-stream",
		"single-mismatch-first-tail-stream", "sibling-mismatch-first-stream", "representative-mismatch-first-stream",
		"sibling-peer-first-tail-stream", "single-mismatch-bound-stream", "sibling-peer-bound-tail-stream",
		"single-mismatch-bound-multi-stream", "sibling-mismatch-bound-multi-stream",
	} {
		t.Run(mode, func(t *testing.T) {
			root := filepath.Join(base, mode)
			o := claudeWinnerOptions(t, root, "owned")
			at := time.Date(2026, 7, 17, 8, 0, 5, 0, time.UTC)
			const raw, donor = "claude-opus-5-5", "s|msg"
			proxy, other := "", "a"
			if strings.Contains(mode, "-sid") {
				proxy = donor
			}
			if strings.Contains(mode, "mismatch") {
				proxy = "x"
			}
			if strings.Contains(mode, "peer") {
				proxy = other
			}
			if strings.HasPrefix(mode, "same") {
				other = donor
			}
			if strings.HasPrefix(mode, "representative") {
				other = "z"
			}
			mismatch := proxy != "" && proxy != donor
			message := portOverlapSession("session:2", "claude", raw, "session_log", donor, at, 100, 30)
			source := portActualCCS(t, root, message,
				portOverlapSession("proxy-a", "claude", raw, "proxy", proxy, at, 100, 30))
			importSource := func(data, source string, n uint64) {
				t.Helper()
				im, _ := portOverlapImporter(t, data)
				p := portOverlapPreview(t, im, source, "Asia/Shanghai")
				r := portOverlapCommit(t, im, p)
				if r.RequestsInserted != n || p.RequestsSkippedDuplicateOfProxy != 1 {
					t.Fatalf("inserted=%d duplicates=%d", r.RequestsInserted, p.RequestsSkippedDuplicateOfProxy)
				}
			}
			reimport := func(data string, n uint64) {
				t.Helper()
				importSource(data, source, n)
			}
			if mismatch {
				seed := portActualCCS(t, testutil.RecycledTempDir(t), message,
					portOverlapSession("proxy-a", "claude", raw, "proxy", donor, at, 100, 30))
				importSource(o.DataDir, seed, 1)
			} else {
				reimport(o.DataDir, 1)
			}
			editPositionFixture(t, o.DataDir, func(db *sql.DB) {
				if mismatch {
					if _, err := db.Exec("UPDATE usage_events SET session_id=? WHERE event_key LIKE 'ccs|claude|proxy|%'", proxy); err != nil {
						t.Fatal(err)
					}
				}
				res, err := db.Exec("UPDATE event_aliases SET identity_value='s|msg|2' WHERE identity_scheme='claude-message' AND identity_value=?", model.IdentityPair(donor, "2"))
				if err != nil {
					t.Fatal(err)
				}
				if n, err := res.RowsAffected(); n != 1 || err != nil {
					t.Fatalf("legacy aliases=%d: %v", n, err)
				}
			})
			reject := func() {
				t.Helper()
				im, _ := portOverlapImporter(t, o.DataDir)
				_, err := im.Preview(t.Context(), source, ccsimport.PreviewOptions{SourceDayTimezone: "Asia/Shanghai", MaxSourceBytes: 2 << 20})
				if err == nil || !strings.Contains(err.Error(), "身份冲突") {
					t.Fatalf("mismatched proxy: %v", err)
				}
			}
			switch {
			case strings.Contains(mode, "-bound-"):
				// A previous reimport attached the incompatible tuple alongside the old alias.
				editPositionFixture(t, o.DataDir, func(db *sql.DB) {
					if strings.Contains(mode, "-multi-") {
						if _, err := db.Exec("INSERT INTO event_aliases(event_id,app,identity_scheme,identity_value) SELECT event_id,app,identity_scheme,'x|aux' FROM event_aliases WHERE identity_value='s|msg|2'"); err != nil {
							t.Fatal(err)
						}
					}
					if _, err := db.Exec("INSERT INTO event_aliases(event_id,app,identity_scheme,identity_value) SELECT event_id,app,identity_scheme,? FROM event_aliases WHERE identity_value='s|msg|2'", model.IdentityPair(donor, "2")); err != nil {
						t.Fatal(err)
					}
				})
			case strings.Contains(mode, "-first-") && mismatch:
				reject()
			case strings.Contains(mode, "-first-"):
				reimport(o.DataDir, 0)
			}
			total := 130
			if strings.HasSuffix(mode, "stream") {
				total = 150
			}
			write := func(name, session string) {
				line := func(uuid string, when time.Time, in int) string {
					body := portReviewClaudeLine(session, "2", when.Format(time.RFC3339), raw, in, 30)
					return strings.Replace(body, "{", `{"requestId":"req","uuid":"`+uuid+`",`, 1)
				}
				var body string
				if !strings.Contains(mode, "-tail-") {
					body = line("u1", at, 100)
				}
				if total == 150 {
					body += line("u2", at.Add(time.Second), 120)
				}
				portWrite(t, filepath.Join(root, "logs", "p", name+".jsonl"), body)
			}
			staged := strings.HasPrefix(mode, "sibling-staged")
			if mode == "same-before" || mode == "same-stream" || staged {
				write("two", other)
				upgradeReading(t, o, "copy", 0, 0)
			}
			write("one", donor)
			if mode == "same-later" || staged {
				upgradeReading(t, o, "one", 0, 0)
			}
			if !strings.HasPrefix(mode, "single") {
				write("two", other)
			}
			if strings.HasPrefix(mode, "sibling-three") || staged {
				write("three", "b")
			}
			if strings.HasPrefix(mode, "sibling-dup") {
				write("three", donor)
			}
			if strings.HasPrefix(mode, "sibling-paged") {
				for i := range 66 {
					write(fmt.Sprintf("more-%03d", i), fmt.Sprintf("b%03d", i))
				}
			}
			upgradeReading(t, o, "upgrade", 0, 0)
			upgradeReading(t, o, "reopen", 0, 0)
			if mismatch {
				checkUpgradeReading(t, o, "separate", 2, 280, 220)
				reject()
				o.Refresh = true
				checkUpgradeReading(t, o, "force", 2, 280, 220)
				editPositionFixture(t, o.DataDir, func(db *sql.DB) {
					var owners int
					err := db.QueryRow("SELECT COUNT(DISTINCT event_id) FROM event_origins WHERE origin_kind IN ('ccs_request','native_file')").Scan(&owners)
					if err != nil || owners != 2 {
						t.Fatalf("origin owners=%d: %v", owners, err)
					}
					if strings.Contains(mode, "-multi-") {
						var n int
						err := db.QueryRow("SELECT COUNT(*) FROM event_aliases JOIN event_origins USING(event_id) WHERE origin_kind='ccs_request' AND identity_value IN ('x|aux','s|msg|2')").Scan(&n)
						if err != nil || n != 2 {
							t.Fatalf("retained proxy aliases=%d: %v", n, err)
						}
					}
				})
				return
			}
			reimport(o.DataDir, 0)
			upgradeReading(t, o, "after", 1, total)
			o.Refresh = true
			upgradeReading(t, o, "force", 1, total)
			reimport(o.DataDir, 0)
			upgradeReading(t, o, "repeat", 1, total)
			cold := claudeWinnerOptions(t, root, "cold")
			reimport(cold.DataDir, 1)
			upgradeReading(t, cold, "fresh", 1, total)
		})
	}
}

// Recreate the evidence layouts without invoking an old binary. 4133735
// kept B and a single unframed origin. 291e793 selected A on line 1
// while leaving both framed positions attached to the same fact.
func seedWorkBuddyUpgrade(t *testing.T, dir string, b model.UsageEvent, direct bool) {
	t.Helper()
	editPositionFixture(t, dir, func(db *sql.DB) {
		exec := func(stmt string, args ...any) {
			t.Helper()
			if _, err := db.Exec(stmt, args...); err != nil {
				t.Fatal(err)
			}
		}
		var id int64
		keep := b.RecordID
		if !direct {
			keep = "s\x1fr"
		}
		if err := db.QueryRow("SELECT id FROM usage_events WHERE record_id=?", keep).Scan(&id); err != nil {
			t.Fatal(err)
		}
		exec("UPDATE event_aliases SET event_id=?", id)
		exec("UPDATE event_origins SET event_id=?", id)
		exec("DELETE FROM usage_events WHERE id<>?", id)
		exec("UPDATE usage_events SET event_key=?", b.LegacyNativeSourceKey())
		exec("DELETE FROM history_meta WHERE key LIKE 'native_winner_key:%'")
		if direct {
			exec("DELETE FROM event_origins")
			exec("UPDATE event_aliases SET identity_value=? WHERE identity_value=?", b.SessionID+"|"+b.RecordID, model.IdentityPair(b.SessionID, b.RecordID))
		}
		exec("INSERT INTO event_origins(event_id,app,origin_kind,origin_key,parser_revision) VALUES (?,?,'native_file',?,1)", id, b.Agent.String(), b.LegacyNativeSourceKey())
		exec("UPDATE source_files SET context_revision='7|workbuddy-model-v2'")
	})
}

func TestLegacyWorkBuddyTerminalIdentity(t *testing.T) {
	parallelPortFixture(t)
	base := testutil.RecycledTempDir(t)
	for _, app := range []model.AgentKind{model.WorkBuddy, model.WorkBuddyAI} {
		for _, mode := range []string{"mixed", "mixed-tied", "mixed-leading", "cut", "cut-staged", "cut-reverse"} {
			t.Run(app.String()+"/"+mode, func(t *testing.T) {
				root := filepath.Join(base, app.String(), mode)
				logs := filepath.Join(root, "logs")
				path := filepath.Join(logs, "proj", "session.jsonl")
				o := portReportOptions(filepath.Join(root, "owned"), []report.SourcePlan{{Agent: app, Root: logs}})
				const start = 1791900000123
				cut := strings.HasPrefix(mode, "cut")
				sid := "x|y"
				if cut {
					sid = "s"
				}
				line := func(raw, session, record string, input int, ms int64) string {
					body := strings.Replace(nativePairLine(app, session, record, input), "hy3", raw, 1)
					return strings.ReplaceAll(strings.Replace(body, "1791900000123", strconv.FormatInt(ms, 10), 1), "SEP", "\\u001f")
				}
				a, b := line("mSEP"+sid, "s", "r", 9, start), line("m", sid, "sSEPr", 9, start)
				portWrite(t, path, b+a)
				upgradeReading(t, o, "seed", 2, 20)
				original := model.UsageEvent{Agent: app, TS: time.UnixMilli(start).UTC(), Model: "m", SessionID: sid, RecordID: "s\x1fr", InputTokens: 9, OutputTokens: 1, SourcePath: path}
				seedWorkBuddyUpgrade(t, o.DataDir, original, true)
				nextB := line("m", sid, "sSEPr", 29, start+2)
				total := 50
				nextA := line("mSEP"+sid, "s", "r", 19, start+3)
				if mode == "mixed-tied" {
					nextA, total = line("mSEP"+sid, "s", "r", 29, start+2), 60
				}
				body := b + nextB + a + nextA
				if mode == "mixed-leading" {
					body = a + nextA + b + nextB
				}
				if cut {
					if mode == "cut-staged" {
						portWrite(t, path, b+nextB)
						checkUpgradeReading(t, o, "B", 1, 30, 29)
					}
					ta := int64(start + 3)
					if mode == "cut-reverse" {
						ta = start + 1
					}
					body = b + nextB + line("new", "s", "r", 19, ta)
					portWrite(t, path, body)
					for i := range 3 {
						o.Refresh = i == 2
						r := readUpgradeSummary(t, o, "missing A")
						if r.Totals.Requests != 1 || r.Totals.Tokens.Total().String() != "30" || len(r.Warnings) == 0 {
							t.Fatalf("read %d: expected B and a warning, got %+v %v", i, r.Totals, r.Warnings)
						}
					}
					body += a
				}
				portWrite(t, path, body)
				upgradeReading(t, o, "complete", 2, total)
				editPositionFixture(t, o.DataDir, func(db *sql.DB) {
					var n int
					err := db.QueryRow(`SELECT COUNT(*) FROM event_aliases a JOIN usage_events u ON a.event_id=u.id
						WHERE a.identity_scheme='workbuddy-message' AND
						 ((u.record_id=? AND a.identity_value=?) OR (u.record_id='r' AND a.identity_value='s|r'))`,
						original.RecordID, model.IdentityPair(sid, original.RecordID)).Scan(&n)
					if err != nil || n != 2 {
						t.Fatalf("verified aliases=%d: %v", n, err)
					}
				})
				o.Refresh = true
				upgradeReading(t, o, "force", 2, total)
			})
		}
	}
}

func TestLegacyUpgradeWorkBuddy(t *testing.T) {
	parallelPortFixture(t)
	base := testutil.RecycledTempDir(t)
	for _, app := range []model.AgentKind{model.WorkBuddy, model.WorkBuddyAI} {
		for _, mode := range []string{
			"move-plain", "move-B", "move-A", "move-both", "move-reverse", "move-earlier", "move-file", "move-old",
			"direct-earlier", "direct-move", "direct-move-reverse", "stay-earlier", "stay-normal", "move-replace", "move-staged", "direct-normal",
			"direct-earlier-reverse", "direct-A", "direct-B", "direct-equal", "direct-equal-reverse", "direct-earlier-staged", "direct-earlier-model", "direct-move-earlier",
			"direct-earlier-overwritten", "move-stranded",
			"direct-tied", "direct-tied-reverse", "direct-tied-append",
		} {
			t.Run(app.String()+"/"+mode, func(t *testing.T) {
				root := filepath.Join(base, app.String(), mode)
				logs := filepath.Join(root, "logs")
				path := filepath.Join(logs, "proj", "session.jsonl")
				o := portReportOptions(filepath.Join(root, "owned"), []report.SourcePlan{{Agent: app, Root: logs}})
				line := func(raw, record string, input int, ms int64) string {
					body := strings.Replace(nativePairLine(app, "s", record, input), "hy3", raw, 1)
					return strings.ReplaceAll(strings.Replace(body, "1791900000123", strconv.FormatInt(ms, 10), 1), "SEP", `\u001f`)
				}
				const start int64 = 1791900000123
				a, b := line("m", "sSEPr", 9, start), line("mSEPs", "r", 9, start)
				portWrite(t, path, b+a)
				upgradeReading(t, o, "seed", 2, 20)
				original := model.UsageEvent{Agent: app, TS: time.UnixMilli(start).UTC(), Model: "m\x1fs", SessionID: "s", RecordID: "r", InputTokens: 9, OutputTokens: 1, SourcePath: path}
				direct := strings.HasPrefix(mode, "direct-")
				seedWorkBuddyUpgrade(t, o.DataDir, original, direct)
				owner := func(phase, want string) {
					t.Helper()
					editPositionFixture(t, o.DataDir, func(db *sql.DB) {
						var got string
						err := db.QueryRow("SELECT record_id FROM usage_events JOIN event_origins ON event_id=usage_events.id WHERE origin_key=?", original.NativeSourceKey()).Scan(&got)
						if err != nil || got != want {
							t.Fatalf("%s: original B belongs to %q, want %q: %v", phase, got, want, err)
						}
					})
				}
				if !direct {
					owner("base", "s\x1fr")
				}
				ta, tb := start+1, start+2
				if strings.Contains(mode, "earlier") {
					ta, tb = tb, ta
				}
				if strings.Contains(mode, "equal") {
					tb = ta
				}
				raw := "mSEPs"
				if mode == "move-replace" || mode == "direct-earlier-model" {
					raw = "new"
				}
				nextA, nextB := line("m", "sSEPr", 19, ta), line(raw, "r", 29, tb)
				if mode == "direct-earlier-overwritten" {
					// 3a42dd6 wrote the terminal of B before trying to split A.
					terminal := original
					terminal.TS, terminal.Line, terminal.InputTokens = time.UnixMilli(tb).UTC(), 3, 29
					editPositionFixture(t, o.DataDir, func(db *sql.DB) {
						if _, err := db.Exec("UPDATE usage_events SET ts_nanos=?,input_tokens='29'", terminal.TS.Nanosecond()); err != nil {
							t.Fatal(err)
						}
						if _, err := db.Exec("INSERT INTO event_origins(event_id,app,origin_kind,origin_key,parser_revision) SELECT id,app,'native_file',?,1 FROM usage_events", terminal.NativeSourceKey()); err != nil {
							t.Fatal(err)
						}
					})
				}
				tail, total := nextA+nextB, 50
				if strings.HasPrefix(mode, "direct-tied") {
					portWrite(t, path, b+nextB)
					checkUpgradeReading(t, o, "B terminal", 1, 30, 29)
					nextA = line("m", "sSEPr", 29, tb)
					tail, total = nextA+nextB, 60
				}
				if strings.HasSuffix(mode, "reverse") {
					tail = nextB + nextA
				}
				switch mode {
				case "move-plain", "move-old", "move-stranded":
					tail, total = "", 20
				case "move-B", "move-staged", "direct-B":
					tail, total = nextB, 40
				case "move-A", "direct-A":
					tail, total = nextA, 30
				}
				prefix := "{}\n"
				if strings.HasPrefix(mode, "stay-") || direct && !strings.Contains(mode, "move") {
					prefix = ""
				}
				if mode == "move-old" {
					prefix = strings.Repeat(prefix, 9)
				}
				dest := path
				if mode == "move-file" {
					portWrite(t, path, "{}\n")
					dest = filepath.Join(logs, "proj", "next.jsonl")
				}
				if mode == "direct-earlier-staged" {
					upgradeReading(t, o, "pre", 2, 20)
				}
				check := func(phase string) {
					t.Helper()
					upgradeReading(t, o, phase, 2, total)
					if !direct {
						owner(phase, "r")
					}
				}
				portWrite(t, dest, prefix+b+a+tail)
				if mode == "direct-tied-append" {
					portWrite(t, dest, b+nextB+a+nextA)
				}
				if mode == "move-stranded" {
					// Both facts exist, but B's old line still belongs to A.
					upgradeReading(t, o, "split", 2, 20)
					editPositionFixture(t, o.DataDir, func(db *sql.DB) {
						if _, err := db.Exec("UPDATE event_origins SET event_id=(SELECT id FROM usage_events WHERE record_id<>'r') WHERE origin_key=?", original.NativeSourceKey()); err != nil {
							t.Fatal(err)
						}
						if _, err := db.Exec("UPDATE source_files SET context_revision='7|workbuddy-model-v5'"); err != nil {
							t.Fatal(err)
						}
					})
				}
				check("upgrade")
				check("reopen")
				o.Refresh = true
				check("force")
				if mode == "move-staged" {
					tail += nextA
					total = 50
					portWrite(t, dest, prefix+b+a+tail)
					check("advanced")
				}
				check("repeat")
				portWrite(t, path, b+a+tail)
				check("restore")
				check("restored-force")
				o.DataDir = filepath.Join(root, "cold")
				upgradeReading(t, o, "fresh", 2, total)
			})
		}
	}
}
