package integration_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestClaudeCopyRepresentativeAndProjectConverge(t *testing.T) {
	parent := testutil.RecycledTempDir(t)
	for _, order := range []string{"za", "az"} {
		t.Run(order, func(t *testing.T) { checkClaudeCycles(t, filepath.Join(parent, order), order, true) })
	}
}

func TestClaudeCopiesAdvanceTogether(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	opts := claudeWinnerOptions(t, root, "owned")
	s := portService(t)
	for _, phase := range []string{"shared", "advanced", "unchanged"} {
		for _, session := range []string{"a", "z"} {
			first := claudeWinnerLine(session, "C:/"+session, 7, true)
			if phase == "advanced" {
				first += strings.NewReplacer("15:00:00", "15:00:01", "\"uuid\":\"uuid\"", "\"uuid\":\"final\"").Replace(claudeWinnerLine(session, "C:/"+session, 5, true))
			}
			if phase != "unchanged" {
				portWrite(t, filepath.Join(root, "logs", session+".jsonl"), first)
			}
		}
		got, err := s.Summary(t.Context(), opts)
		if err != nil {
			t.Fatal(err)
		}
		s.Release(got.QueryID)
		want := "5"
		if phase == "shared" {
			want = "7"
		}
		if got.Totals.Requests != 1 || got.Totals.Tokens.Input.String() != want || len(got.Warnings) > 0 {
			t.Errorf("%s wanted 1 request and %s input: %+v / %v", phase, want, got.Totals, got.Warnings)
		}
	}
}

// A copied stream can already contain several observations, or several
// sessions can keep sharing a terminal after another session advances.
func TestClaudeStreamForkConverges(t *testing.T) {
	parent := testutil.RecycledTempDir(t)
	for _, tc := range []struct {
		name, sessions, advanced, remaining string
		multiline, moveAnchor               bool
	}{
		{"shared prefix", "az", "a", "z", true, false},
		{"one of three", "amz", "a", "m", false, false},
		{"two of three", "amz", "mz", "a", true, true},
		{"moving representative", "az", "a", "z", true, true},
		// The lowest session ID may first arrive as every existing
		// session advances to the next shared terminal.
		{"new representative", "z", "az", "", false, false},
		{"new representative of copies", "mz", "amz", "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(parent, tc.name)
			opts := claudeWinnerOptions(t, root, "owned")
			s := portService(t)
			save := func(sessions string, advance bool) {
				for _, r := range sessions {
					id := string(r)
					line := func(seq, input int) string {
						return strings.NewReplacer("15:00:00", fmt.Sprintf("15:00:0%d", seq), `"uuid":"uuid"`, fmt.Sprintf(`"uuid":"step%d"`, seq)).Replace(claudeWinnerLine(id, "C:/"+id, input, true))
					}
					prefix := line(1, 7)
					if tc.multiline {
						prefix = line(0, 2) + prefix
					}
					if advance {
						prefix += line(2, 5)
					}
					portWrite(t, filepath.Join(root, "logs", id+".jsonl"), prefix)
				}
			}
			check := func(stage, initial, final string) {
				t.Helper()
				h, err := s.Summary(t.Context(), opts)
				if err != nil {
					t.Fatal(err)
				}
				defer s.Release(h.QueryID)
				page, err := s.QueryEvents(t.Context(), h.QueryID, query.EventFilter{})
				if err != nil {
					t.Fatal(err)
				}
				expected := make(map[string]string)
				if initial != "" {
					expected[initial] = "7"
				}
				total, cost := "10", "0.000013"
				if final != "" {
					expected[final] = "5"
					if initial == "" {
						cost = "0.000015"
					} else {
						total, cost = "20", "0.000028"
					}
				}
				if int(h.Totals.Requests) != len(expected) || len(page.Rows) != len(expected) ||
					h.Totals.Tokens.Total().String() != total || h.Totals.CostUSD.String() != cost || len(h.Warnings) != 0 {
					t.Errorf("%s want %v at %s, got %d requests and %s tokens at %s, warnings %v", stage, expected, cost, h.Totals.Requests, h.Totals.Tokens.Total(), h.Totals.CostUSD.String(), h.Warnings)
					return
				}
				for _, row := range page.Rows {
					if row.Project != "C:/"+row.SessionID || expected[row.SessionID] != row.Input.String() {
						t.Errorf("%s got %s@%s input %s, wanted %v", stage, row.SessionID, row.Project, row.Input, expected)
					}
					delete(expected, row.SessionID)
				}
			}
			if tc.moveAnchor {
				save("z", false)
				check("anchor", "z", "")
			}
			save(tc.sessions, false)
			check("shared", tc.sessions[:1], "")
			save(tc.advanced, true)
			remaining := tc.remaining
			check("advance", remaining, tc.advanced[:1])
			check("replay", remaining, tc.advanced[:1])
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			db, err := sqliteengine.OpenReadOnly(filepath.Join(opts.DataDir, "history.db"), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			var copies int
			err = db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM event_aliases WHERE identity_scheme='claude-copy'").Scan(&copies)
			wantCopies := 2
			if remaining == "" {
				wantCopies = 1
			}
			if closeErr := db.Close(); err != nil || closeErr != nil || copies != wantCopies {
				t.Fatalf("copy keys=%d, want %d: %v / %v", copies, wantCopies, err, closeErr)
			}
			s = portService(t)
			check("restart", remaining, tc.advanced[:1])
			opts.Refresh = true
			check("forced", remaining, tc.advanced[:1])
			opts = claudeWinnerOptions(t, root, "cold")
			check("cold", remaining, tc.advanced[:1])
		})
	}
}

func TestClaudeCopyCannotMergePastAHigherTerminal(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	opts := claudeWinnerOptions(t, root, "owned")
	a, z := filepath.Join(root, "logs", "a.jsonl"), filepath.Join(root, "logs", "z.jsonl")
	portWrite(t, a, strings.Replace(claudeWinnerLine("a", "C:/a", 7, false), "15:00:00", "15:00:01", 1))
	portWrite(t, z, claudeWinnerLine("z", "C:/z", 7, false))
	s := portService(t)
	check := func(stage string) {
		t.Helper()
		got, err := s.Summary(t.Context(), opts)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Release(got.QueryID)
		if got.Totals.Requests != 2 || got.Totals.Tokens.Total().String() != "20" {
			t.Fatalf("%s merged conflicting terminals: %+v / %v", stage, got.Totals, got.Warnings)
		}
	}
	check("distinct")
	// A later terminal is already durable. Seeing only an older pair of
	// copies on disk cannot authorize deleting either accepted request.
	portWrite(t, a, claudeWinnerLine("a", "C:/a", 7, true))
	portWrite(t, z, claudeWinnerLine("z", "C:/z", 7, true))
	check("older copies")
	opts.Refresh = true
	check("rescan")
}

func TestClaudeCopyLegacyOwnerRequiresOneReparse(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	opts := claudeWinnerOptions(t, root, "owned")
	ctx := t.Context()
	s := portService(t)
	for _, session := range []string{"z", "a"} {
		portWrite(t, filepath.Join(root, "logs", session+".jsonl"), claudeWinnerLine(session, "C:/"+session, 7, true))
		got, err := s.Summary(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		s.Release(got.QueryID)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(opts.DataDir, "history.db")
	db, err := sqliteengine.OpenReadWrite(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(ctx, "UPDATE usage_events SET session_id='z',project_key='C:/z',session_initial_cwd='C:/z',event_cwd='C:/z'; DELETE FROM history_meta WHERE key LIKE 'claude_winner_key:%'; UPDATE source_files SET context_revision=replace(context_revision,'|claude-terminal-v1','')")
	if closeErr := db.Close(); err != nil || closeErr != nil {
		t.Fatalf("seed %v / %v", err, closeErr)
	}
	prior := portAGRegistrations(t, opts.DataDir)
	for _, phase := range []string{"upgrade", "restart", "forced"} {
		s = portService(t)
		opts.Refresh = phase == "forced"
		checkClaudeWinner(t, s, opts, phase, "a", "C:/a")
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		for i, reg := range portAGRegistrations(t, opts.DataDir) {
			want := prior[i].Observations + 1
			if opts.Refresh {
				want++
			}
			if reg.Observations != want || !strings.HasSuffix(reg.ContextRevision, "|claude-terminal-v1") || reg.Fingerprint != prior[i].Fingerprint {
				t.Fatalf("%s: register %+v, prior %+v", phase, reg, prior[i])
			}
		}
	}
	ro, err := sqliteengine.OpenReadOnly(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	var aliases, origins int
	var key, winner string
	err = ro.QueryRowContext(ctx, "SELECT event_key,(SELECT count(*) FROM event_aliases),(SELECT count(*) FROM event_origins),(SELECT value FROM history_meta WHERE key='claude_winner_key:1') FROM usage_events WHERE id=1").Scan(&key, &aliases, &origins, &winner)
	if err != nil || aliases != 3 || origins != 2 || !strings.Contains(key, "z.jsonl|0|") || !strings.Contains(winner, "a.jsonl|0|") {
		t.Fatalf("anchor %q winner %q aliases=%d origins=%d / %v", key, winner, aliases, origins, err)
	}
}

func TestClaudeCopyRequiresEqualTerminalObservations(t *testing.T) {
	parent := testutil.RecycledTempDir(t)
	for _, mode := range []string{"independent", "missing UUID", "split", "partial-first", "terminal-first", "same-scan", "stale primary", "stale secondary", "later divergence", "other diverges"} {
		t.Run(mode, func(t *testing.T) {
			root := filepath.Join(parent, mode)
			opts := claudeWinnerOptions(t, root, "owned")
			file := func(name string) string { return filepath.Join(root, "logs", name+".jsonl") }
			left, right := claudeWinnerLine("a", "C:/a", 7, true), claudeWinnerLine("z", "C:/z", 7, true)
			final := strings.NewReplacer("15:00:00", "15:00:01", "\"uuid\":\"uuid\"", "\"uuid\":\"final\"").Replace(left)
			addSplit := func(line string, short int) string {
				return strings.Replace(line, "\"input_tokens\":7", fmt.Sprintf("\"input_tokens\":5,\"cache_creation_input_tokens\":2,\"cache_creation\":{\"ephemeral_5m_input_tokens\":%d,\"ephemeral_1h_input_tokens\":%d}", short, 2-short), 1)
			}
			switch mode {
			case "independent":
				right = strings.Replace(right, "\"id\":\"message\"", "\"id\":\"other\"", 1)
			case "missing UUID":
				right = strings.Replace(right, ",\"uuid\":\"uuid\"", "", 1)
			case "split":
				left, right = addSplit(left, 2), addSplit(right, 1)
			}
			s := portService(t)
			check := func(stage string, want uint64) {
				t.Helper()
				got, err := s.Summary(t.Context(), opts)
				if err != nil {
					t.Fatal(err)
				}
				defer s.Release(got.QueryID)
				if got.Totals.Requests != want || got.Totals.Tokens.Total().String() != fmt.Sprint(want*10) {
					t.Errorf("%s: expected %d independent requests, got %+v / %v", stage, want, got.Totals, got.Warnings)
				}
			}
			if mode == "stale primary" || mode == "stale secondary" {
				winner := final
				if mode == "stale secondary" {
					winner = strings.NewReplacer("\"sessionId\":\"a\"", "\"sessionId\":\"z\"", "C:/a", "C:/z").Replace(final)
				}
				portWrite(t, file("prior"), winner)
				check("earlier scan has terminal value", 1)
			}
			portWrite(t, file("a"), left)
			if mode == "partial-first" || mode == "same-scan" {
				check("before final", 1)
			}
			if mode == "partial-first" || mode == "terminal-first" || mode == "same-scan" {
				portWrite(t, file("a"), left+final)
				if mode != "same-scan" {
					check("terminal", 1)
				}
			}
			portWrite(t, file("z"), right)
			if mode == "later divergence" || mode == "other diverges" {
				check("shared partial", 1)
				if mode == "later divergence" {
					portWrite(t, file("a"), left+final)
				} else {
					portWrite(t, file("z"), right+strings.NewReplacer("\"sessionId\":\"a\"", "\"sessionId\":\"z\"", "C:/a", "C:/z").Replace(final))
				}
			}
			check("incremental", 2)
			opts.Refresh = true
			check("forced", 2)
			opts = claudeWinnerOptions(t, root, "cold")
			check("cold", 2)
		})
	}
}

func TestPortClaudeCrossSessionCopiesAndContradictoryEvidence(t *testing.T) {
	for _, c := range []struct {
		name string
		want model.TokenCounts
	}{
		{"copied-and-forked", portTokens(15, 3, 3, 4)}, {"same-tokens-distinct-id", portTokens(20, 4, 6, 8)},
		{"missing-copy-evidence", portTokens(20, 4, 6, 8)}, {"contradictory-tokens", portTokens(109, 4, 6, 8)},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			src, data := filepath.Join(root, "sources"), filepath.Join(root, "owned")
			makeRow := func(session, record, request, uuid, ts string, tokens model.TokenCounts) string {
				obj := map[string]any{"type": "assistant", "sessionId": session, "timestamp": ts, "message": map[string]any{
					"id": record, "model": "claude-opus-5-5", "usage": map[string]uint64{"input_tokens": tokens.Input, "output_tokens": tokens.Output,
						"cache_creation_input_tokens": tokens.CacheWrite, "cache_read_input_tokens": tokens.CacheRead}}}
				if request != "" {
					obj["requestId"] = request
				}
				if uuid != "" {
					obj["uuid"] = uuid
				}
				b, err := json.Marshal(obj)
				if err != nil {
					t.Fatal(err)
				}
				return string(b) + "\n"
			}
			const ts = "2026-09-15T08:00:00.000Z"
			tokens := portTokens(10, 2, 3, 4)
			left := makeRow("s-a", "msg_01", "req_01", "uuid-01", ts, tokens)
			right := ""
			switch c.name {
			case "copied-and-forked":
				right = makeRow("s-b", "msg_01", "req_01", "uuid-01", ts, tokens) + makeRow("s-b", "msg_02", "req_02", "uuid-02", "2026-09-15T08:05:00Z", portTokens(5, 1, 0, 0))
			case "same-tokens-distinct-id":
				left += makeRow("s-a", "msg_02", "req_02", "uuid-02", ts, tokens)
			case "missing-copy-evidence":
				right = makeRow("s-b", "msg_01", "", "", ts, tokens)
			case "contradictory-tokens":
				right = makeRow("s-b", "msg_01", "req_01", "uuid-01", ts, portTokens(99, 2, 3, 4))
			}
			portWrite(t, filepath.Join(src, "proj-a", "sess-a.jsonl"), left)
			if right != "" {
				portWrite(t, filepath.Join(src, "proj-b", "sess-b.jsonl"), right)
			}
			o := portReportOptions(data, []report.SourcePlan{{Agent: model.ClaudeCode, Root: src}})
			o.AsOf = time.Date(2026, 9, 20, 0, 0, 0, 0, time.UTC)
			for _, cycle := range []string{"cold", "independent-service-repeat"} {
				s := portService(t)
				h, err := s.QueryBegin(t.Context(), o, true)
				if err != nil {
					t.Fatal(err)
				}
				got, err := s.QuerySummary(t.Context(), h.QueryID)
				if err != nil || got.Totals.Requests != 2 {
					t.Fatalf("%s identity reconciliation %+v %v", cycle, got.Totals, err)
				}
				portAssertBuckets(t, got.Totals.Tokens, c.want)
				p, err := s.QueryEvents(t.Context(), h.QueryID, query.EventFilter{})
				s.Release(h.QueryID)
				if err != nil || p.Total != 2 || len(p.Rows) != 2 || p.Rows[0].RowID == p.Rows[1].RowID {
					t.Fatalf("%s request identity drill %+v %v", cycle, p, err)
				}
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestPortClaudeMigrationKeepsFrozenQueriesAndCCSAliasOnReimport(t *testing.T) {
	for _, mode := range []string{"unchanged-source-reparse", "ccs-original-target"} {
		t.Run(mode, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			src, data := filepath.Join(root, "sources"), filepath.Join(root, "owned")
			files := []string{filepath.Join(src, "proj-a", "a.jsonl"), filepath.Join(src, "proj-b", "b.jsonl")}
			at := time.Date(2026, 9, 15, 8, 0, 0, 0, time.UTC)
			for i, path := range files {
				portWrite(t, path, portClaudeMigrationLine([]string{"s-a", "s-b"}[i], at, 10, 2, ""))
			}
			o := portReportOptions(data, []report.SourcePlan{{Agent: model.ClaudeCode, Root: src}})
			o.AsOf = at.AddDate(0, 0, 1)
			s := portService(t)
			ctx := t.Context()
			old, err := s.QueryBegin(ctx, o, true)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Release(old.QueryID)
			assert := func(id string, count, tokens uint64) {
				t.Helper()
				got, err := s.QuerySummary(ctx, id)
				if err != nil || got.Totals.Requests != count || got.Totals.Tokens.Total().String() != fmt.Sprint(tokens) {
					t.Fatalf("count %d and tokens %d expected: %+v %v", count, tokens, got.Totals, err)
				}
				p, err := s.QueryEvents(ctx, id, query.EventFilter{})
				if err != nil || p.Total != count || uint64(len(p.Rows)) != count {
					t.Fatalf("summary and drill don't agree: %+v %v", p, err)
				}
			}
			assert(old.QueryID, 2, 38)
			ccsPath := ""
			if mode == "ccs-original-target" {
				ccsPath = portActualCCS(t, root, portOverlapSQL{portOverlapRequest, []any{"session:msg_01", "p1", "claude", "claude-opus-5-5", "claude-opus-5-5", 10, 2, 4, 3, "0.5", 200, "s-b", at.Unix(), "session_log", 0}})
				i, _ := portOverlapImporter(t, data)
				if r := portOverlapCommit(t, i, portOverlapPreview(t, i, ccsPath, "Asia/Shanghai")); r.RequestsInserted != 0 {
					t.Fatalf("import target must be original副本 alias before merge: %+v", r)
				}
			}
			for i, path := range files {
				portWrite(t, path, portClaudeMigrationLine([]string{"s-a", "s-b"}[i], at, 10, 2, "copy-final"))
			}
			if mode == "unchanged-source-reparse" {
				db, err := sqliteengine.OpenReadWrite(filepath.Join(data, "history.db"), time.Second)
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				// Model an upgrade where these exact bytes were previously read,
				// but the previous parser did not record copy evidence at all.
				for i, path := range files {
					fi, err := os.Stat(path)
					if err != nil {
						t.Fatal(err)
					}
					if res, err := db.ExecContext(ctx, `UPDATE source_files SET fingerprint=?,size_bytes=?,mtime_ms=?,context_revision='5|disabled-legacy' WHERE path LIKE ?`,
						fmt.Sprintf("%d:%d", fi.Size(), fi.ModTime().UnixMilli()), fi.Size(), fi.ModTime().UnixMilli(), "%proj-"+[]string{"a", "b"}[i]+"%"); err != nil {
						t.Fatal(err)
					} else if n, err := res.RowsAffected(); err != nil || n != 1 {
						t.Fatalf("seed failed to find exactly one registered source: %d %v", n, err)
					}
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
			}
			prior := portAGRegistrations(t, data)
			unchanged := evidenceTree(t, src)
			current, err := s.QueryBegin(ctx, o, true)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Release(current.QueryID)
			assert(current.QueryID, 1, 19)
			assert(old.QueryID, 2, 38)
			after := portAGRegistrations(t, data)
			for i, reg := range after {
				if reg.Observations != prior[i].Observations+1 || !strings.HasPrefix(reg.ContextRevision, fmt.Sprintf("%d|", report.ParseRulesRevision)) ||
					mode == "unchanged-source-reparse" && reg.Fingerprint != prior[i].Fingerprint {
					t.Fatalf("reparse must follow only revision change in %s: %+v -> %+v", mode, prior[i], reg)
				}
			}
			if !sameHashes(unchanged, evidenceTree(t, src)) {
				t.Fatal("historical merge wrote logs")
			}
			if ccsPath != "" {
				i, _ := portOverlapImporter(t, data)
				if r := portOverlapCommit(t, i, portOverlapPreview(t, i, ccsPath, "Asia/Shanghai")); r.RequestsInserted != 0 {
					t.Fatalf("CCS reimport resurrected merged native fact: %+v", r)
				}
				latest, err := s.QueryBegin(ctx, o, true)
				if err != nil {
					t.Fatal(err)
				}
				defer s.Release(latest.QueryID)
				assert(latest.QueryID, 1, 19)
			}
		})
	}
}

func TestPortClaudeMigrationTerminalStreamAndConflictBridge(t *testing.T) {
	for _, streaming := range []bool{true, false} {
		t.Run(fmt.Sprint(streaming), func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			src, data := filepath.Join(root, "sources"), filepath.Join(root, "owned")
			at := time.Date(2026, 9, 15, 8, 0, 0, 0, time.UTC)
			body := ""
			wantModels, wantTotal := uint64(2), "134"
			if streaming {
				body = portClaudeMigrationLine("s-a", at, 5, 1, "partial")
				at = at.Add(500 * time.Millisecond)
				wantModels, wantTotal = 1, "19"
			}
			portWrite(t, filepath.Join(src, "proj-a", "a.jsonl"), body+portClaudeMigrationLine("s-a", at, 10, 2, "final"))
			portWrite(t, filepath.Join(src, "proj-b", "b.jsonl"), portClaudeMigrationLine("s-b", at, 10, 2, "final"))
			if !streaming {
				portWrite(t, filepath.Join(src, "proj-c", "c.jsonl"), portClaudeMigrationLine("s-c", at, 99, 9, "final"))
			}
			o := portReportOptions(data, []report.SourcePlan{{Agent: model.ClaudeCode, Root: src}})
			o.AsOf = at.AddDate(0, 0, 1)
			s := portService(t)
			got, err := s.Summary(t.Context(), o)
			if err != nil || got.Totals.Requests != wantModels || got.Totals.Tokens.Total().String() != wantTotal {
				t.Fatalf("streaming/repeated evidence %+v %v", got.Totals, err)
			}
		})
	}
}

func portClaudeMigrationLine(session string, at time.Time, in, out uint64, uuid string) string {
	fields := ""
	if uuid != "" {
		fields = fmt.Sprintf(`,"requestId":"req_01","uuid":%q`, uuid)
	}
	return fmt.Sprintf(`{"type":"assistant","sessionId":%q,"timestamp":%q%s,"message":{"id":"msg_01","model":"claude-opus-5-5","usage":{"input_tokens":%d,"output_tokens":%d,"cache_creation_input_tokens":3,"cache_read_input_tokens":4}}}`+"\n",
		session, at.Format(time.RFC3339Nano), fields, in, out)
}
