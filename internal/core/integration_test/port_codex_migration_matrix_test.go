package integration_test

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestPortCodexPinnedOldIdentityMigrationMatrix(t *testing.T) {
	ctx := t.Context()
	at := time.Date(2026, 11, 7, 16, 0, 0, 0, time.UTC)
	const session, rawModel = "s", "gpt-5.1"
	u := codexPortUsage{input: 1000, output: 100, write: 100, read: 600, total: 1100}
	type testCase struct {
		name                             string
		events                           int
		compaction, batch, fork, missing bool
	}
	for _, tc := range []testCase{
		{name: "migration_with_record_count_time_gap_restores_three_requests", events: 3},
		{name: "review_normal_pair_mapping_still_uses_count_line", events: 1},
		{name: "review_compaction_legacy_mapping_no_extra_fact", events: 1, compaction: true},
		{name: "review_reversed_upgrade_order_and_replays_stay_exact", events: 2, batch: true},
		{name: "migration_legacy_fork_misattributed_row_splits_parent_and_child", events: 2, fork: true},
		{name: "unmappable_legacy_fact_is_kept_when_source_missing", events: 1, missing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := testutil.RecycledTempDir(t)
			logs, owned := filepath.Join(dir, "codex"), filepath.Join(dir, "owned")
			path := filepath.Join(logs, "sessions", "rollout-parent.jsonl")
			_, db := portOverlapImporter(t, owned)
			lines := codexPortStart(at, session, rawModel)
			var old []history.EventWrite
			for i := range tc.events {
				a := at.Add(time.Duration(i) * time.Second)
				b := a.Add(time.Duration(i+1) * time.Millisecond)
				last := u
				if tc.compaction {
					last = codexPortUsage{}
				}
				lines = append(lines, codexPortRecord(a, session, fmt.Sprintf("t%d", i+1), fmt.Sprintf("r%d", i+1), u), codexPortCount(b, last, u))
				if i == 0 || tc.batch {
					line, stamp := uint64(len(lines)-1), b
					if tc.compaction {
						line, stamp = line-1, a
					}
					old = append(old, codexPortWeakSeed(path, session, rawModel, line, stamp, u))
				}
			}
			if tc.fork {
				lines = lines[:4]
				child := append([]codexPortLine{codexPortStart(at.Add(2*time.Second), "child", rawModel)[0]}, lines...)
				child = append(child, codexPortStart(at.Add(2*time.Second), "child", rawModel)[1],
					codexPortRecord(at.Add(time.Second), "child", "t2", "r2", u), codexPortCount(at.Add(time.Second+2*time.Millisecond), u, u))
				portWrite(t, filepath.Join(logs, "sessions", "rollout-child.jsonl"), string(codexPortJSONL(t, child)))
			}
			if tc.missing {
				if err := os.MkdirAll(logs, 0700); err != nil {
					t.Fatal(err)
				}
			} else {
				write := lines
				if tc.batch {
					write = lines[:4]
				}
				portWrite(t, path, string(codexPortJSONL(t, write)))
			}
			for _, seed := range old {
				if _, err := db.WriteCollected(ctx, []history.EventWrite{seed}, nil); err != nil {
					t.Fatal(err)
				}
			}
			baseline := codexPortReadRows(t, ctx, db)
			if len(baseline) != 1 || baseline[0].RecordID != nil {
				t.Fatalf("expected one old weak fact: %+v", baseline)
			}
			opts := portReportOptions(owned, []report.SourcePlan{{Agent: model.Codex, Root: logs}})
			s := portService(t)
			verify := func(service *report.Service, expected int) {
				t.Helper()
				r, err := service.Summary(ctx, opts)
				if err != nil || r.Totals.Requests != uint64(expected) || r.Totals.Tokens.Total().String() != fmt.Sprint(1100*expected) {
					t.Fatalf("recovering old history has wrong totals %+v / %v", r.Totals, err)
				}
				service.Release(r.QueryID)
				rows := codexPortReadRows(t, ctx, db)
				if len(rows) != expected || rows[0].ID != baseline[0].ID {
					t.Fatalf("weak correction discarded primary fact id: %+v", rows)
				}
				if tc.missing {
					if !reflect.DeepEqual(rows, baseline) {
						t.Fatalf("unmapped fact should be unchanged: before %+v after %+v", baseline, rows)
					}
					return
				}
				for i, row := range rows {
					usage, err := row.TokensParsed()
					expectSession := session
					if tc.fork && i == 1 {
						expectSession = "child"
					}
					if err != nil || usage != old[0].Tokens || row.RecordID == nil || *row.RecordID != fmt.Sprintf("r%d", i+1) ||
						row.SessionID == nil || *row.SessionID != expectSession || row.TsSeconds != at.Add(time.Duration(i)*time.Second).Unix() || row.TsNanos != 0 {
						t.Fatalf("wrong mapped record identity/time/tokens: id=%d row=%+v, usage=%+v, error=%v", i, row, usage, err)
					}
				}
			}
			if tc.batch {
				verify(s, 1)
				portWrite(t, path, string(codexPortJSONL(t, lines)))
			}
			verify(s, tc.events)
			opts.Refresh = true
			verify(s, tc.events)
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			verify(portService(t), tc.events)
		})
	}
}

func TestPortCodexSamePathModelReparseRejectsOldModelCCSReimport(t *testing.T) {
	ctx := t.Context()
	dir := testutil.RecycledTempDir(t)
	logs, owned := filepath.Join(dir, "codex"), filepath.Join(dir, "owned")
	path := filepath.Join(logs, "sessions", "rollout-model.jsonl")
	at := time.Date(2026, 10, 22, 8, 0, 2, 0, time.UTC)
	const session, oldModel, nextModel = "s-model", "model-a", "model-b"
	usage := codexPortUsage{input: 100, output: 10, read: 20, total: 110}
	im, db := portOverlapImporter(t, owned)
	old := codexPortWeakSeed(path, session, oldModel, 3, at, usage)
	if _, err := db.WriteCollected(ctx, []history.EventWrite{old}, nil); err != nil {
		t.Fatal(err)
	}
	sql, err := sqliteengine.OpenReadWrite(db.Path(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sql.ExecContext(ctx, "UPDATE usage_events SET parser_revision=1"); err != nil {
		sql.Close()
		t.Fatal(err)
	}
	if err := sql.Close(); err != nil {
		t.Fatal(err)
	}
	before := codexPortReadRows(t, ctx, db)
	lines := append(codexPortStart(at, session, oldModel),
		codexPortMakeLine(at, "event_msg", map[string]any{"type": "thread_settings_applied", "thread_settings": map[string]any{"model": nextModel}}),
		codexPortCount(at, usage, usage))
	portWrite(t, path, string(codexPortJSONL(t, lines)))
	s := portService(t)
	o := portReportOptions(owned, []report.SourcePlan{{Agent: model.Codex, Root: logs}})
	r, err := s.Summary(ctx, o)
	if err != nil || r.Totals.Requests != 1 || r.Totals.Tokens.Total().String() != "110" {
		t.Fatalf("same origin model correction duplicated old fact: %+v, %v", r.Totals, err)
	}
	rows := codexPortReadRows(t, ctx, db)
	if len(rows) != 1 || rows[0].ID != before[0].ID || rows[0].EventKey != old.EventKey || rows[0].ModelRaw != nextModel || rows[0].ParserRevision != history.ParserRevision {
		t.Fatalf("same origin lost stable fact ownership: %+v", rows)
	}
	source := portActualCCS(t, dir, portOverlapSQL{portOverlapRequest, []any{
		"codex_thread:synthetic:usage:old-model", "p", "codex", oldModel, oldModel, 80, 10, 20, 0, "0", 200, session, at.Unix(), "codex_session", 2,
	}})
	p := portOverlapPreview(t, im, source, "UTC")
	if p.RequestsImportable != 0 || p.RequestsSkippedOtherApp != 1 ||
		portOverlapCommit(t, im, p).RequestsInserted != 0 || !reflect.DeepEqual(rows, codexPortReadRows(t, ctx, db)) {
		t.Fatalf("old-model CCS Codex row mutated corrected fact: preview %+v", p)
	}
}
