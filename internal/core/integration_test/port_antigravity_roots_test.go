package integration_test

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestPortAntigravityParentBrainFingerprintRestoration(t *testing.T) {
	for _, c := range []struct {
		name              string
		original, revised uint64
	}{{"retract", 80, 0}, {"reinstate", 0, 80}, {"numeric-correction", 80, 60}} {
		t.Run(c.name, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			source, owned := filepath.Join(root, "source"), filepath.Join(root, "owned")
			path := portAGTranscript(source)
			portWrite(t, path, portAGLine(c.original))
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			s := portService(t)
			p, b := portAGOptions(owned, source), portAGOptions(owned, filepath.Join(source, "brain"))
			init := portAGReread(t, s, p, c.original, c.original != 0)
			portWrite(t, path, portAGLine(c.revised))
			r := portAGReread(t, s, b, c.revised, true)
			if r != init+1 {
				t.Fatalf("brain revision generation %d not subsequent to %d", r, init)
			}
			portWrite(t, path, portAGLine(c.original))
			if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
				t.Fatal(err)
			}
			if after, err := os.Stat(path); err != nil || !after.ModTime().Equal(before.ModTime()) || after.Size() != before.Size() {
				t.Fatalf("metadata must match the old cache key: %v -> %v %v", before, after, err)
			}
			portAGReread(t, portService(t), portAGOptions(filepath.Join(root, "cold"), source), c.original, c.original != 0)
			if restored := portAGReread(t, s, p, c.original, true); restored != r+1 {
				t.Fatalf("restoration generation %d not subsequent to %d", restored, r)
			}
			portAGReread(t, s, p, c.original, false)
		})
	}
}

func TestPortAntigravityParentBrainRetainsMatchingFingerprintsAndRestoresProject(t *testing.T) {
	for _, mapping := range []bool{false, true} {
		t.Run(fmt.Sprint(mapping), func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			source, owned := filepath.Join(root, "source"), filepath.Join(root, "owned")
			brain := filepath.Join(source, "brain")
			portWrite(t, portAGTranscript(source), portAGLine(80))
			if mapping {
				for _, m := range []struct{ path, name string }{{source, "parent"}, {brain, "brain"}} {
					portAGExec(t, filepath.Join(m.path, "conversation_summaries.db"), `CREATE TABLE conversation_summaries(conversation_id TEXT,workspace_uris TEXT);
INSERT INTO conversation_summaries VALUES ('synthetic','["file:///C:/synthetic-workspace/`+m.name+`"]');`)
				}
			}
			s := portService(t)
			parent, child := portAGOptions(owned, source), portAGOptions(owned, brain)
			first := portAGReread(t, s, parent, 80, true)
			if !mapping {
				second := portAGReread(t, s, child, 80, false)
				got := portAGRegistrations(t, owned)
				if second != first || len(got) != 2 || got[0].Fingerprint == "" || got[0].Fingerprint != got[1].Fingerprint || got[0].ContextRevision != got[1].ContextRevision {
					t.Fatalf("equivalent roots diverged: gen %d -> %d, registrations %+v", first, second, got)
				}
				portAGReread(t, s, parent, 80, false)
				after := portAGRegistrations(t, owned)
				for i := range got {
					if got[i].Fingerprint != after[i].Fingerprint || !reflect.DeepEqual(got[i].LastSuccessUTC, after[i].LastSuccessUTC) {
						t.Fatalf("same root and bytes were reparsed: %+v -> %+v", got[i], after[i])
					}
				}
				return
			}
			portAGAssertProject(t, owned, "C:/synthetic-workspace/parent")
			portAGReread(t, s, child, 80, true)
			portAGAssertProject(t, owned, "C:/synthetic-workspace/brain")
			portAGReread(t, s, parent, 80, true)
			portAGAssertProject(t, owned, "C:/synthetic-workspace/parent")
		})
	}
}

func TestPortAntigravityFingerprintInvalidationFailureRollsBackRetraction(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	source, owned := filepath.Join(root, "source"), filepath.Join(root, "owned")
	path := portAGTranscript(source)
	portWrite(t, path, portAGLine(80))
	s := portService(t)
	p, b := portAGOptions(owned, source), portAGOptions(owned, filepath.Join(source, "brain"))
	prior := portAGReread(t, s, p, 80, true)
	registered := portAGRegistrations(t, owned)
	dbPath := filepath.Join(owned, "history.db")
	portAGExec(t, dbPath, `CREATE TRIGGER deny_obsolete_fingerprint BEFORE UPDATE OF fingerprint ON source_files
WHEN OLD.fingerprint <> '' AND NEW.fingerprint = '' BEGIN SELECT RAISE(ABORT, 'obsolete-fingerprint-invalidation-denied'); END;`)
	portWrite(t, path, portAGLine(0))
	if _, _, err := s.CollectOnly(t.Context(), b); err == nil || !strings.Contains(err.Error(), "obsolete-fingerprint-invalidation-denied") {
		t.Fatalf("injected transaction did not abort: %v", err)
	}
	if gen := portAGStoredState(t, owned, 80); gen != prior || !reflect.DeepEqual(registered, portAGRegistrations(t, owned)) {
		t.Fatalf("abort leaked history mutations: prior %d, current %d", prior, gen)
	}
	portAGExec(t, dbPath, "DROP TRIGGER deny_obsolete_fingerprint")
	if after := portAGReread(t, s, b, 0, true); after != prior+1 {
		t.Fatalf("healthy retry generation %d not subsequent to %d", after, prior)
	}
}

func TestPortAntigravityNativeProjectionAttributionInQuery(t *testing.T) {
	type native struct {
		step          byte
		base, display string
	}
	type row struct {
		step  byte
		model string
		input uint64
	}
	plan := func(step, in uint64, name string) map[string]any {
		var raw any
		if name != "" {
			raw = name
		}
		return map[string]any{"step_index": step, "type": "PLANNER_RESPONSE", "source": "MODEL", "status": "DONE", "created_at": "2026-11-28T12:00:00Z",
			"input_tokens": in, "output_tokens": 3, "model": raw}
	}
	selectModel := func(step uint64, name string) map[string]any {
		return map[string]any{"step_index": step, "type": "USER_INPUT", "source": "USER_EXPLICIT", "content": "<USER_REQUEST>synthetic</USER_REQUEST><USER_SETTINGS_CHANGE>The user changed setting `Model Selection` from Existing to " + name + ".</USER_SETTINGS_CHANGE>"}
	}
	checkpoint := plan(7, 70, "gemini-flash-worker-agy")
	checkpoint["type"], checkpoint["source"] = "CHECKPOINT", "SYSTEM"
	for _, c := range []struct {
		name       string
		transcript []map[string]any
		natives    []native
		want       []row
	}{
		{"invalid-display-fallback", []map[string]any{plan(1, 80, "")}, []native{{1, "Provider/Concrete:v1", "---"}}, []row{{1, "Provider/Concrete:v1", 80}}},
		{"invalid-both", []map[string]any{plan(1, 80, "")}, []native{{1, "provider/-._", "---"}}, []row{{1, "unknown", 80}}},
		{"worker-and-orchestrator", []map[string]any{selectModel(1, "Trusted Concrete (High)"), plan(2, 20, "gemini-flash-worker-agy"), plan(3, 30, ""), selectModel(4, "Orchestrator (Neon)"), plan(5, 50, ""), plan(6, 60, ""), checkpoint},
			[]native{{2, "worker-base", "Worker Concrete (High)"}, {5, "planner-base", "Planner Concrete (High)"}, {7, "checkpoint-base", "Must Not Backfill"}},
			[]row{{2, "worker-concrete-high", 20}, {3, "trusted-concrete-high", 30}, {5, "planner-concrete-high", 50}, {6, "unknown", 60}, {7, "unknown", 70}}},
		{"invalid-native-placeholders", []map[string]any{plan(1, 80, ""), plan(2, 81, ""), plan(3, 82, ""), plan(4, 83, "")},
			[]native{{1, "Model/Base:v1", " (UnKnOwN) "}, {2, "Model/Base:v2", "(NoNe)"}, {3, "Model/Base:v3", "Model/None-XL:v2"}, {4, "(Unknown)", "(NONE)"}},
			[]row{{1, "Model/Base:v1", 80}, {2, "Model/Base:v2", 81}, {3, "Model/None-XL:v2", 82}, {4, "unknown", 83}}},
		{"replace-transcript-placeholders", []map[string]any{plan(1, 40, " (uNKNOWN) "), plan(2, 41, "(NoNe)"), plan(3, 42, ""), plan(4, 43, "Provider/Unknown-XL:v1")},
			[]native{{1, "base-visible", "Certain Native (High)"}, {2, "base-visible", "Certain Native (Low)"}, {4, "base-visible", "Must Not Override"}},
			[]row{{1, "certain-native-high", 40}, {2, "certain-native-low", 41}, {3, "unknown", 42}, {4, "Provider/Unknown-XL:v1", 43}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			source, owned := filepath.Join(root, "source"), filepath.Join(root, "owned")
			var body strings.Builder
			for _, row := range c.transcript {
				b, err := json.Marshal(row)
				if err != nil {
					t.Fatal(err)
				}
				body.Write(b)
				body.WriteByte('\n')
			}
			portWrite(t, portAGTranscript(source), body.String())
			dir := filepath.Join(source, "conversations")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			var sql strings.Builder
			sql.WriteString(`CREATE TABLE steps(idx INTEGER PRIMARY KEY, step_type INTEGER, metadata BLOB);
CREATE TABLE gen_metadata(idx INTEGER PRIMARY KEY, data BLOB);`)
			for _, entry := range c.natives {
				meta := []byte{0xa2, 0x01, 2, 0x18, entry.step}
				response := append(portAGProtoField(19, []byte(entry.base)), portAGProtoField(21, []byte(entry.display))...)
				fmt.Fprintf(&sql, "INSERT INTO steps VALUES (%d,15,X'%x');INSERT INTO gen_metadata VALUES (%d,X'%x');", entry.step, meta, entry.step, portAGProtoField(1, response))
			}
			portAGExec(t, filepath.Join(dir, "synthetic.db"), sql.String())
			before := evidenceTree(t, source)
			s := portService(t)
			o := portAGOptions(owned, source)
			var ids map[string]string
			var replayGen uint64
			for iteration := range 2 {
				h, err := s.QueryBegin(t.Context(), o, true)
				if err != nil {
					t.Fatal(err)
				}
				sum, err := s.QuerySummary(t.Context(), h.QueryID)
				wantInput := uint64(0)
				for _, r := range c.want {
					wantInput += r.input
				}
				if err != nil || sum.Totals.Requests != uint64(len(c.want)) || sum.Totals.Tokens.Input.String() != fmt.Sprint(wantInput) || sum.Totals.Tokens.Output.String() != fmt.Sprint(len(c.want)*3) {
					t.Fatalf("native metadata dropped usage: %+v %v", sum.Totals, err)
				}
				p, err := s.QueryEvents(t.Context(), h.QueryID, query.EventFilter{})
				s.Release(h.QueryID)
				if err != nil || len(p.Rows) != len(c.want) {
					t.Fatalf("native projection drill %+v %v", p, err)
				}
				currentIDs := make(map[string]string)
				for _, expected := range c.want {
					id := fmt.Sprint(expected.step)
					for _, got := range p.Rows {
						if got.RecordID != id {
							continue
						}
						if got.Model != expected.model || got.Input.String() != fmt.Sprint(expected.input) || got.Output.String() != "3" {
							t.Fatalf("step %d projected %+v, expected %+v", expected.step, got, expected)
						}
						currentIDs[id] = got.RowID
					}
				}
				if len(currentIDs) != len(c.want) || iteration != 0 && (h.Generation != replayGen || !reflect.DeepEqual(currentIDs, ids)) {
					t.Fatalf("missing or rewritten requests: %v vs %v gen %d vs %d", currentIDs, ids, h.Generation, replayGen)
				}
				ids, replayGen = currentIDs, h.Generation
			}
			if !sameHashes(before, evidenceTree(t, source)) {
				t.Fatal("report projection rewrote Antigravity source")
			}
		})
	}
}

func portAGProtoField(id uint64, value []byte) []byte {
	b := binary.AppendUvarint(nil, id<<3|2)
	return append(binary.AppendUvarint(b, uint64(len(value))), value...)
}

func portAGExec(t *testing.T, dbPath, sql string) {
	t.Helper()
	db, err := sqliteengine.OpenReadWrite(dbPath, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(t.Context(), sql)
	if closeErr := db.Close(); err != nil || closeErr != nil {
		t.Fatalf("synthetic SQL fixture %v %v", err, closeErr)
	}
}

func portAGTranscript(root string) string {
	return filepath.Join(root, "brain", "synthetic", ".system_generated", "logs", "transcript.jsonl")
}

func portAGLine(in uint64) string {
	return fmt.Sprintf(`{"step_index":1,"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","created_at":"2026-11-28T12:00:00Z","input_tokens":%d,"model":"fixture"}`+"\n", in)
}

func portAGOptions(data, source string) report.SummaryOptions {
	o := portReportOptions(data, []report.SourcePlan{{Agent: model.AntigravityCLI, Root: source}})
	o.AsOf = time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
	return o
}

func portAGReread(t *testing.T, s *report.Service, o report.SummaryOptions, input uint64, changed bool) uint64 {
	t.Helper()
	gen, did, err := s.CollectOnly(t.Context(), o)
	if err != nil || did != changed {
		t.Fatalf("collection changed=%v want %v gen=%d, %v", did, changed, gen, err)
	}
	if stored := portAGStoredState(t, o.DataDir, input); stored != gen {
		t.Fatalf("generation %d did not persist: %d", gen, stored)
	}
	return gen
}

func portAGStoredState(t *testing.T, owned string, input uint64) uint64 {
	t.Helper()
	var seen []string
	gen := portAGReadHistory(t, owned, func(row history.Row) { seen = append(seen, row.InputTokens) })
	if input == 0 && len(seen) != 0 || input != 0 && (len(seen) != 1 || seen[0] != fmt.Sprint(input)) {
		t.Fatalf("persisted input facts %v, wanted %d", seen, input)
	}
	return gen
}

func portAGAssertProject(t *testing.T, owned, project string) {
	t.Helper()
	n := 0
	portAGReadHistory(t, owned, func(row history.Row) {
		n++
		if row.ProjectKey == nil || *row.ProjectKey != project {
			t.Fatalf("persisted workspace projection %q: %+v", project, row)
		}
	})
	if n != 1 {
		t.Fatalf("workspace projection changed the number of rows: %d", n)
	}
}

func portAGReadHistory(t *testing.T, owned string, fn func(history.Row)) uint64 {
	t.Helper()
	ctx := t.Context()
	db, err := history.Open(ctx, filepath.Join(owned, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	r, err := db.ReadSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := r.ForEachRowBatchWindow(ctx, history.RowWindow{}, 8, func(rows []history.Row) error {
		for _, row := range rows {
			fn(row)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	g, err := r.Generation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func portAGRegistrations(t *testing.T, owned string) []history.StoredSourceFile {
	t.Helper()
	db, err := history.Open(t.Context(), filepath.Join(owned, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	got, err := db.SourceFiles(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return got
}
