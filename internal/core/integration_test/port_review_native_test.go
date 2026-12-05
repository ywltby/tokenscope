package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func portReviewClaudeLine(session, record, stamp, name string, input, output int) string {
	return fmt.Sprintf("{\"type\":\"assistant\",\"timestamp\":%q,\"sessionId\":%q,\"message\":{\"id\":%q,\"model\":%q,\"usage\":{\"input_tokens\":%d,\"output_tokens\":%d}}}\n",
		stamp, session, record, name, input, output)
}

func portReviewWeakCodex(session, stamp string, input, output int) string {
	return fmt.Sprintf("{\"type\":\"session_meta\",\"payload\":{\"id\":%q,\"cwd\":\"C:/synthetic\"}}\n", session) +
		"{\"type\":\"turn_context\",\"payload\":{\"model\":\"gpt-5.6-sol\"}}\n" +
		fmt.Sprintf("{\"type\":\"event_msg\",\"timestamp\":%q,\"payload\":{\"type\":\"token_count\",\"info\":{\"last_token_usage\":{\"input_tokens\":%d,\"output_tokens\":%d,\"cached_input_tokens\":0,\"cache_write_input_tokens\":0,\"reasoning_output_tokens\":0,\"total_tokens\":%d}}}}\n",
			stamp, input, output, input+output)
}

func portReviewOneEvent(t *testing.T, s *report.Service, o report.SummaryOptions, input, output, stamp string) {
	t.Helper()
	r := portPinnedGroupView(t, s, o, aggregate.ByDay)
	defer s.Release(r.QueryID)
	page, err := s.QueryEvents(context.Background(), r.QueryID, query.EventFilter{})
	if err != nil || r.Totals.Requests != 1 || page.Total != 1 || len(page.Rows) != 1 ||
		page.Rows[0].Input.String() != input || page.Rows[0].Output.String() != output {
		t.Fatalf("one persisted fact changed or grew duplicates: byDay=%+v rows=%+v err=%v", r.Groups, page, err)
	}
	if stamp != "" {
		var cursor struct {
			TS string `json:"ts"`
		}
		parseErr := json.Unmarshal([]byte(page.Rows[0].Cursor), &cursor)
		if parseErr != nil || cursor.TS != stamp {
			t.Fatalf("replayed fact moved from earliest instant: row=%+v want=%s, error=%v", page.Rows[0], stamp, parseErr)
		}
	}
}

func TestPortImportReviewCodexArchiveMoveAndIdenticalCopyDoNotDoubleCount(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	logs, data := filepath.Join(root, "codex"), filepath.Join(root, "owned")
	main := filepath.Join(logs, "sessions", "2026", "07", "17", "rollout-a.jsonl")
	archive := filepath.Join(logs, "archived_sessions", "2026", "07", "17", "rollout-a.jsonl")
	clone := filepath.Join(filepath.Dir(main), "rollout-copy.jsonl")
	const stamp = "2026-07-17T15:02:00Z"
	contents := portReviewWeakCodex("sess-1", stamp, 100, 20)
	portWrite(t, main, contents)
	o := portReportOptions(data, []report.SourcePlan{{Agent: model.Codex, Root: logs}})
	s := portService(t)
	portReviewOneEvent(t, s, o, "100", "20", stamp)
	if err := os.MkdirAll(filepath.Dir(archive), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(main, archive); err != nil {
		t.Fatal(err)
	}
	portReviewOneEvent(t, s, o, "100", "20", stamp)
	portWrite(t, clone, contents)
	portReviewOneEvent(t, s, o, "100", "20", stamp)
}

func TestPortImportReviewCodexReplayUsesEarliestTimestamp(t *testing.T) {
	const earlier, later = "2026-07-17T15:02:00Z", "2026-07-18T16:08:00Z"
	for _, full := range []bool{false, true} {
		t.Run(fmt.Sprintf("full=%t", full), func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			logs, data := filepath.Join(root, "codex"), filepath.Join(root, "owned")
			portWrite(t, filepath.Join(logs, "rollout-a.jsonl"), portReviewWeakCodex("sess-1", earlier, 750, 100))
			putLater := func() {
				portWrite(t, filepath.Join(logs, "rollout-b.jsonl"), portReviewWeakCodex("sess-1", later, 750, 100))
			}
			if full {
				putLater()
			}
			o := portReportOptions(data, []report.SourcePlan{{Agent: model.Codex, Root: logs}})
			s := portService(t)
			portReviewOneEvent(t, s, o, "750", "100", earlier)
			if !full {
				putLater()
				portReviewOneEvent(t, s, o, "750", "100", earlier)
			}
			o.Refresh = true
			portReviewOneEvent(t, s, o, "750", "100", earlier)
		})
	}
}

func TestPortImportReviewLegacyV10CodexCacheThenRescanKeepsIdentity(t *testing.T) {
	ctx := context.Background()
	root := testutil.RecycledTempDir(t)
	old, data, logs := filepath.Join(root, "old"), filepath.Join(root, "owned"), filepath.Join(root, "codex")
	path := filepath.Join(old, "cache.db")
	if err := os.MkdirAll(old, 0700); err != nil {
		t.Fatal(err)
	}
	db, err := sqliteengine.OpenReadWrite(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const stamp = "2026-07-17T15:02:00Z"
	if _, err := db.ExecContext(ctx, "CREATE TABLE meta(key TEXT PRIMARY KEY,value TEXT NOT NULL);"+
		"INSERT INTO meta VALUES('schema_version','10');"+
		"CREATE TABLE files(id INTEGER PRIMARY KEY,path TEXT NOT NULL,root TEXT NOT NULL,agent TEXT NOT NULL,size INTEGER NOT NULL,mtime_ms INTEGER NOT NULL);"+
		"CREATE TABLE events(file_id INTEGER NOT NULL,ts TEXT NOT NULL,record_id TEXT NOT NULL,model TEXT NOT NULL,session_id TEXT NOT NULL,project TEXT NOT NULL,session_initial_cwd TEXT,event_cwd TEXT,input INTEGER NOT NULL,output INTEGER NOT NULL,cache_write INTEGER NOT NULL,cache_read INTEGER NOT NULL);"); err != nil {
		t.Fatal(err)
	}
	rollout := filepath.Join(logs, "sessions", "2026", "07", "17", "rollout-m.jsonl")
	if _, err := db.ExecContext(ctx, "INSERT INTO files VALUES(1,?,?,'codex',100,200)", rollout, logs); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO events VALUES(1,?,'','gpt-5.6-sol','sess-9','C:/synthetic','C:/synthetic',NULL,120,30,0,0)", stamp); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	before := evidenceTree(t, old)
	opts := portReportOptions(data, []report.SourcePlan{})
	opts.LegacyCachePath = path
	s := portService(t)
	portReviewOneEvent(t, s, opts, "120", "30", stamp)
	_, h := portOverlapImporter(t, data)
	if migrated, err := h.LegacyMigrated(ctx); err != nil || !migrated {
		t.Fatalf("v10 input was not actually migrated: %v, %v", migrated, err)
	}
	sourceProof, err := sqliteengine.OpenReadWrite(h.Path(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer sourceProof.Close()
	var aliases int
	if err := sourceProof.QueryRowContext(ctx, "SELECT COUNT(*) FROM event_aliases").Scan(&aliases); err != nil || aliases != 1 {
		t.Fatalf("migration did not register the conservative replay witness: %d, %v", aliases, err)
	}
	portWrite(t, rollout, portReviewWeakCodex("sess-9", stamp, 120, 30))
	opts.SourcePlans = []report.SourcePlan{{Agent: model.Codex, Root: logs}}
	portReviewOneEvent(t, s, opts, "120", "30", stamp)
	if !sameHashes(before, evidenceTree(t, old)) {
		t.Fatal("v10 source mutated during migration/rescan")
	}
}

func TestPortImportReviewClaudeStaleAndSameTimeCopyConverge(t *testing.T) {
	const stamp = "2026-07-17T08:00:05Z"
	for _, order := range []string{"stale", "tied-full", "tied-small-first", "tied-large-first"} {
		t.Run(order, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			logs, data := filepath.Join(root, "claude"), filepath.Join(root, "owned")
			main := filepath.Join(logs, "projects", "p")
			lowTime := stamp
			lowOut, hiOut := 20, 50
			if order == "stale" {
				lowTime, lowOut, hiOut = "2026-07-17T08:00:01Z", 5, 20
			}
			put := func(name, time string, output int) {
				portWrite(t, filepath.Join(main, name), portReviewClaudeLine("s1", "m1", time, "claude-opus-5-5", 100, output))
			}
			opts := portReportOptions(data, []report.SourcePlan{{Agent: model.ClaudeCode, Root: logs}})
			s := portService(t)
			if order == "tied-small-first" || order == "tied-full" {
				put("a.jsonl", lowTime, lowOut)
			}
			if order != "tied-small-first" {
				put("b.jsonl", stamp, hiOut)
				portReviewOneEvent(t, s, opts, "100", fmt.Sprint(hiOut), stamp)
			} else {
				portReviewOneEvent(t, s, opts, "100", fmt.Sprint(lowOut), stamp)
			}
			if order == "tied-small-first" {
				put("b.jsonl", stamp, hiOut)
			} else if order != "tied-full" {
				put("a.jsonl", lowTime, lowOut)
			}
			portReviewOneEvent(t, s, opts, "100", fmt.Sprint(hiOut), stamp)
			opts.Refresh = true
			portReviewOneEvent(t, s, opts, "100", fmt.Sprint(hiOut), stamp)
			if order == "stale" {
				portWrite(t, filepath.Join(main, "c.jsonl"), portReviewClaudeLine("s1", "m2", "2026-07-17T09:00:01Z", "claude-opus-5-5", 10, 1))
				r := portPinnedGroupView(t, s, opts, aggregate.ByDay)
				if r.Totals.Requests != 2 || r.Totals.Tokens.Input.String() != "110" || r.Totals.Tokens.Output.String() != "21" {
					t.Fatalf("independent new request displaced a settled terminal fact: %+v", r.Groups)
				}
			}
		})
	}
}

func TestPortImportReviewCCSSessionDonatesAliasAcrossRealCollectionAndWire(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	logs, data := filepath.Join(root, "claude"), filepath.Join(root, "owned")
	at := time.Date(2026, 7, 17, 8, 0, 5, 0, time.UTC)
	const name = "claude-opus-5-5"
	for _, importOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("donor_without_proxy=%t", importOnly), func(t *testing.T) {
			dir := filepath.Join(root, t.Name())
			// Subtest names are identifiers, not caller-supplied paths.
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			rows := []portOverlapSQL{portOverlapSession("session:msg-a", "claude", name, "session_log", "s1", at, 100, 30)}
			if !importOnly {
				rows = append(rows, portOverlapSession("proxy-a", "claude", name, "proxy", "", at, 100, 30))
			}
			path := portActualCCS(t, dir, rows...)
			o := portReportOptions(filepath.Join(data, fmt.Sprint(importOnly)), []report.SourcePlan{{Agent: model.ClaudeCode, Root: filepath.Join(logs, fmt.Sprint(importOnly))}})
			im, h := portOverlapImporter(t, o.DataDir)
			p := portOverlapPreview(t, im, path, "Asia/Shanghai")
			wantSkipped := uint64(1)
			if importOnly {
				wantSkipped = 0
			}
			if p.RequestsSkippedDuplicateOfProxy != wantSkipped || p.WouldInsert != 1 || p.RequestsImportable != 1 {
				t.Fatalf("proxy and session rows did not form one fact: %+v", p)
			}
			portReviewAssertWire(t, p, []string{"plan_id", "requests_total", "requests_importable", "requests_skipped_duplicate_of_proxy", "would_insert", "would_overlap", "overlap_unresolved", "overlap_examples", "net_new_tokens", "rollups_total", "records_without_project", "history_generation", "source_day_timezone"}, "planId")
			committed := portOverlapCommit(t, im, p)
			portReviewAssertWire(t, committed, []string{"run_id", "requests_inserted", "requests_overlap", "rollups_snapshotted", "net_new_tokens", "generation_after"}, "runId")
			if committed.RequestsInserted != 1 {
				t.Fatalf("invalid completed import: %+v", committed)
			}
			ctx := context.Background()
			proofDB, err := sqliteengine.OpenReadWrite(h.Path(), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer proofDB.Close()
			var aliases int
			if err := proofDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM event_aliases WHERE identity_scheme='claude-message' AND identity_value='s1|msg-a'").Scan(&aliases); err != nil || aliases != 1 {
				t.Fatalf("session identity was not retained: %d, %v", aliases, err)
			}
			portWrite(t, filepath.Join(o.SourcePlans[0].Root, "projects", "p", "s1.jsonl"), portReviewClaudeLine("s1", "msg-a", at.Format(time.RFC3339), name, 100, 30))
			s := portService(t)
			portReviewOneEvent(t, s, o, "100", "30", at.Format(time.RFC3339))
			if n, err := portOverlapFactCount(ctx, h); err != nil || n != 1 {
				t.Fatalf("native collection split import from donor proof: count=%d error=%v", n, err)
			}
		})
	}
	mismatch := "来源时区 Asia/Shanghai 与展示时区不一致"
	portReviewAssertWire(t, aggregate.RollupCoverage{DetailBuckets: 1, TimezoneMismatch: &mismatch}, []string{"detail_buckets", "timezone_mismatch"}, "timezoneMismatch")
}

func portReviewAssertWire(t *testing.T, v any, want []string, forbidden string) {
	t.Helper()
	wire, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(wire, &obj); err != nil {
		t.Fatal(err)
	}
	for _, key := range want {
		if _, ok := obj[key]; !ok {
			t.Errorf("missing wire key %q in %s", key, wire)
		}
	}
	if _, ok := obj[forbidden]; ok {
		t.Errorf("unexpected camelCase key %q in %s", forbidden, wire)
	}
}

func TestPortImportReviewMalformedSourceRecordDoesNotRollBackValidFact(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	data, logs := filepath.Join(root, "owned"), filepath.Join(root, "claude")
	const stamp = "2026-07-17T08:00:01Z"
	bad := portReviewClaudeLine("s1", "bad", stamp, "", 5, 5)
	valid := portReviewClaudeLine("s1", "m1", "2026-07-17T08:00:02Z", "claude-opus-5-5", 100, 10)
	portWrite(t, filepath.Join(logs, "projects", "p", "s1.jsonl"), bad+valid)
	o := portReportOptions(data, []report.SourcePlan{{Agent: model.ClaudeCode, Root: logs}})
	s := portService(t)
	r := portPinnedGroupView(t, s, o, aggregate.ByDay)
	if r.Totals.Requests != 1 || r.Totals.Tokens.Input.String() != "100" ||
		!slices.ContainsFunc(r.Sources, func(v report.SourceReport) bool { return v.Stats.BadLines > 0 }) {
		t.Fatalf("malformed row erased valid usage or was discarded without a diagnostic: %+v", r)
	}
	portWrite(t, filepath.Join(logs, "projects", "p", "s2.jsonl"), bad)
	portReviewOneEvent(t, s, o, "100", "10", "2026-07-17T08:00:02Z")
}
