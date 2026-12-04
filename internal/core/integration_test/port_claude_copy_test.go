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
