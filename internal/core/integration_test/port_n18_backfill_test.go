package integration_test

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelid"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestPortN18ClaudeSplitBackfillFromOldContextAndWarmReplay(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	source, data := filepath.Join(root, "projects"), filepath.Join(root, "owned")
	path := filepath.Join(source, "proj-a", "sess.jsonl")
	portWrite(t, path, `{"type":"assistant","sessionId":"s1","timestamp":"2026-07-17T08:00:00Z","message":{"id":"m1","model":"claude-sonnet-4-5","usage":{"input_tokens":1000,"output_tokens":10,"cache_creation_input_tokens":2000000,"cache_read_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":1000000,"ephemeral_1h_input_tokens":1000000}}}}`)
	before := evidenceTree(t, source)
	o := portReportOptions(data, []report.SourcePlan{{Agent: model.ClaudeCode, Root: source}})
	s := portService(t)
	ctx := t.Context()
	first, change, err := s.CollectOnly(ctx, o)
	if err != nil || !change {
		t.Fatalf("initial registration %d %v %v", first, change, err)
	}
	dbPath := filepath.Join(data, "history.db")
	read := func() (history.Row, model.TokenCounts) {
		t.Helper()
		rows := portN18Rows(t, dbPath)
		if len(rows) != 1 {
			t.Fatalf("not exactly one durable request: %+v", rows)
		}
		tokens, err := rows[0].TokensParsed()
		if err != nil {
			t.Fatal(err)
		}
		return rows[0], tokens
	}
	initial, current := read()
	if !current.CacheWriteSplitKnown || current.CacheWrite != 2_000_000 || current.CacheWrite5m != 1_000_000 || current.CacheWrite1h != 1_000_000 {
		t.Fatalf("fixture missing current split evidence: %+v", current)
	}
	portAGExec(t, dbPath, `UPDATE usage_events SET parser_revision=2,cache_write_5m=NULL,cache_write_1h=NULL;
UPDATE event_origins SET parser_revision=2;
UPDATE event_file_observations SET parser_revision=2,cache_write_5m=NULL,cache_write_1h=NULL;
UPDATE source_files SET context_revision='3|disabled-legacy';`)
	if _, old := read(); old.CacheWriteSplitKnown || old.CacheWrite != 2_000_000 {
		t.Fatalf("old write evidence does not reproduce historical row: %+v", old)
	}
	gen, changed, err := s.CollectOnly(ctx, o)
	if err != nil || !changed || gen != first+1 {
		t.Fatalf("same-file legacy context not reparsed %d, %v, %v", gen, changed, err)
	}
	row, repaired := read()
	if row.ID != initial.ID || repaired != current || row.ParserRevision == 2 {
		t.Fatalf("reparse replaced or left split unknown: %+v %+v", row, repaired)
	}
	if next, changed, err := s.CollectOnly(ctx, o); err != nil || changed || next != gen {
		t.Fatalf("current fingerprint was not a stable no-write hit: %d %v %v", next, changed, err)
	}
	if after, tokens := read(); after.ID != row.ID || tokens != repaired || !sameHashes(before, evidenceTree(t, source)) {
		t.Fatalf("warm hit changed fact or source: %+v %+v", after, tokens)
	}
}

func TestPortN18CodexV2DifferentModelAndSameFactReplay(t *testing.T) {
	for _, count := range []int{1, 2} {
		t.Run(fmt.Sprintf("existing-%d", count), func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			path := filepath.Join(root, "history.db")
			ctx := t.Context()
			db, err := history.Open(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			models := []string{"gpt-5.6-sol", "gpt-5.6-luna", "gpt-5.6-terra"}
			makeRow := func(key, raw string, ver int64) history.EventWrite {
				at := time.Date(2026, 7, 17, 15, 0, 0, 0, time.UTC)
				session, project := "s1", "/work/codex"
				return history.EventWrite{EventKey: key, App: model.Codex, TS: at, ObservedAt: at, ModelRaw: raw, ModelIdentity: modelid.Parse(raw).IdentityKey(),
					SessionID: &session, ProjectKey: &project, Tokens: portTokens(100, 5, 0, 0), Precedence: history.NativeLog,
					Aliases: []history.EventAlias{{App: model.Codex, Scheme: "codex-usage", Value: "s1|" + raw + "|100|5|0|0"}},
					Origins: []history.EventOrigin{{App: model.Codex, Key: key, Kind: "native_file", ParserRevision: ver}}}
			}
			for i := range count {
				w := makeRow(fmt.Sprintf("old-%d", i), models[i], 2)
				if got, err := db.WriteCollected(ctx, []history.EventWrite{w}, nil); err != nil || got.Inserted != 1 {
					t.Fatalf("seed revision v2 %+v %v", got, err)
				}
			}
			portAGExec(t, path, "UPDATE usage_events SET parser_revision=2")
			before := portN18Rows(t, path)
			w := makeRow("current", models[count], 3)
			if class, err := db.ClassifyWrite(ctx, w); err != nil || class != history.Insert || !reflect.DeepEqual(before, portN18Rows(t, path)) {
				t.Fatalf("classification edited or failed to distinguish prior model: %s %v", class, err)
			}
			if got, err := db.WriteCollected(ctx, []history.EventWrite{w}, nil); err != nil || got.Inserted != 1 || got.Updated != 0 || got.ModelsCorrected != 0 || got.AmbiguousModels != 0 || got.Conflicts != 0 {
				t.Fatalf("v2 valid rows wrongly targeted as defective: %+v %v", got, err)
			}
			for i, key := range []string{"old-0", "same-via-alias", "replay-via-alias"} {
				if got, err := db.WriteCollected(ctx, []history.EventWrite{makeRow(key, models[0], 3)}, nil); err != nil || got.Inserted != 0 || i == 0 && got.Unchanged != 1 {
					t.Fatalf("same v2 fact was duplicated: %+v %v", got, err)
				}
			}
			stored := portN18Rows(t, path)
			if len(stored) != count+1 {
				t.Fatalf("durable revision facts %+v", stored)
			}
			for _, w := range before {
				i := slices.IndexFunc(stored, func(g history.Row) bool { return g.ID == w.ID })
				// Observing the same fact adds evidence without replacing original
				// tokens, identity or the other v2 record's parse revision.
				if i < 0 || stored[i].ModelRaw != w.ModelRaw || stored[i].InputTokens != "100" ||
					w.EventKey != "old-0" && stored[i].ParserRevision != 2 {
					t.Fatalf("valid v2 record unexpectedly changed %+v -> %+v", w, stored)
				}
			}
			if _, err := os.Stat(path); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func portN18Rows(t *testing.T, path string) []history.Row {
	t.Helper()
	db, err := history.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	r, err := db.ReadSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var result []history.Row
	if err := r.ForEachRowBatchWindow(t.Context(), history.RowWindow{}, 8, func(rows []history.Row) error {
		result = append(result, rows...)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return result
}
