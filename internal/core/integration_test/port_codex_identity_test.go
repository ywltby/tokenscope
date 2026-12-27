package integration_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelid"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/source/codex"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
	"github.com/ywltby/tokenscope/internal/testutil"
)

const codexPortProject = "C:/synthetic/codex-identity"

type codexPortUsage struct{ input, output, write, read, total uint64 }

func (v codexPortUsage) payload() map[string]any {
	return map[string]any{"input_tokens": v.input, "output_tokens": v.output, "cached_input_tokens": v.read,
		"cache_write_input_tokens": v.write, "total_tokens": v.total}
}

type codexPortLine map[string]any

func codexPortMakeLine(at time.Time, typ string, payload map[string]any) codexPortLine {
	return codexPortLine{"timestamp": timeutil.FormatTimestampUTC(at), "type": typ, "payload": payload}
}

func codexPortStart(at time.Time, session, model string) []codexPortLine {
	return []codexPortLine{
		codexPortMakeLine(at, "session_meta", map[string]any{"id": session, "session_id": session, "cwd": codexPortProject}),
		codexPortMakeLine(at, "turn_context", map[string]any{"turn_id": "ctx", "model": model, "cwd": codexPortProject}),
	}
}

func codexPortRecord(at time.Time, session, turn, response string, usage codexPortUsage) codexPortLine {
	return codexPortMakeLine(at, "token_usage_record", map[string]any{"thread_id": session, "session_id": session,
		"response_id": response, "turn_id": turn, "root_turn_id": turn, "usage": usage.payload()})
}

func codexPortCount(at time.Time, last, total codexPortUsage) codexPortLine {
	return codexPortMakeLine(at, "event_msg", map[string]any{"type": "token_count",
		"info": map[string]any{"last_token_usage": last.payload(), "total_token_usage": total.payload(),
			"last_usage_includes_reasoning": false, "model_context_window": 258400}})
}

func codexPortJSONL(t *testing.T, lines []codexPortLine) []byte {
	t.Helper()
	var buf bytes.Buffer
	encode := json.NewEncoder(&buf)
	for _, line := range lines {
		if err := encode.Encode(line); err != nil {
			t.Fatal(err)
		}
	}
	return buf.Bytes()
}

func codexPortWeakSeed(path, session, rawModel string, line uint64, countAt time.Time, usage codexPortUsage) history.EventWrite {
	// This is the old count-row preimage, not a key returned by the new
	// parser. Using its reported mirror here would make this test circular.
	usageEvent := model.UsageEvent{
		TS: countAt, Agent: model.Codex, Model: rawModel, SessionID: session,
		SourcePath: path, Line: line, InputTokens: usage.input - usage.read - usage.write,
		OutputTokens: usage.output, CacheWriteTokens: usage.write, CacheReadTokens: usage.read,
	}
	key := usageEvent.NativeSourceKey()
	return history.EventWrite{EventKey: key, App: model.Codex, TS: countAt, ObservedAt: countAt,
		ModelRaw: rawModel, ModelIdentity: modelid.IdentityKey(rawModel), SessionID: &session,
		ProjectKey: portCodexProjectPointer(), SessionInitialCWD: portCodexProjectPointer(),
		EventCWD: portCodexProjectPointer(), Tokens: usageEvent.TokenCounts(), Precedence: history.NativeLog,
		Aliases: []history.EventAlias{{App: model.Codex, Scheme: "codex-usage",
			Value: fmt.Sprintf("%s|%s|%d|%d|%d|%d", session, rawModel, usageEvent.InputTokens, usageEvent.OutputTokens, usage.write, usage.read)}},
		Origins: []history.EventOrigin{{Kind: "native_file", Key: key, App: model.Codex, ParserRevision: 1}},
	}
}

func portCodexProjectPointer() *string {
	v := codexPortProject
	return &v
}

func TestCodexQuotaNotificationColdAndV7Checkpoint(t *testing.T) {
	for _, mode := range []string{"cold-strong", "cold-compact", "upgrade-strong", "upgrade-compact", "legacy-stamp-only", "extra-origin", "independent-count", "changed-project", "ccs"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			root := testutil.RecycledTempDir(t)
			source, data := filepath.Join(root, "sessions"), filepath.Join(root, "data")
			path := filepath.Join(source, "rollout-quota.jsonl")
			at := time.Date(2026, 7, 17, 15, 2, 0, 0, time.UTC)
			countAt := at.Add(time.Millisecond)
			const session, rawModel = "s", "gpt-5.1"
			u := codexPortUsage{input: 100, output: 5, write: 10, read: 20, total: 105}
			response, last := "r1", u
			if strings.HasSuffix(mode, "compact") {
				response, last = "", codexPortUsage{}
			}
			lines := append(codexPortStart(at, session, rawModel), codexPortRecord(at, session, "t", response, u),
				codexPortMakeLine(at, "event_msg", map[string]any{"type": "token_count", "info": nil, "rate_limits": map[string]any{"primary": map[string]int{"used_percent": 12}}}),
				codexPortCount(countAt, last, u))
			if mode == "independent-count" {
				lines = append(lines, codexPortCount(countAt.Add(time.Second), u, u))
			}
			body := codexPortJSONL(t, lines)
			portWrite(t, path, string(body))
			if err := os.MkdirAll(data, 0700); err != nil {
				t.Fatal(err)
			}
			key := history.SourceFileKey{App: model.Codex, Root: strings.ToLower(source), Path: strings.ToLower(path)}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			rec := history.SourceFileRecord{Key: key, Fingerprint: fmt.Sprintf("%d:%d", info.Size(), info.ModTime().UnixMilli()),
				SizeBytes: uint64(info.Size()), MTimeMS: info.ModTime().UnixMilli(), ContextRevision: "7|"}
			// Real v7 checkpoints only carried the stamp. Supply a content
			// proof separately in the controls to exercise the other guards.
			if mode != "legacy-stamp-only" {
				rec.Fingerprint = codexFileProof(info, body)
			}
			cold := strings.HasPrefix(mode, "cold")
			want := uint64(1)
			if !cold {
				db, err := history.Open(ctx, filepath.Join(data, "history.db"))
				if err != nil {
					t.Fatal(err)
				}
				var seed []history.EventWrite
				if response != "" {
					strong := codexPortWeakSeed(path, session, rawModel, 2, at, u)
					strong.RecordID = &response
					ev := model.UsageEvent{TS: at, Agent: model.Codex, Model: rawModel, SessionID: session, RecordID: response,
						SourcePath: path, Line: 2, InputTokens: 70, OutputTokens: 5, CacheWriteTokens: 10, CacheReadTokens: 20}
					strong.EventKey = ev.NativeSourceKey()
					strong.Origins[0].Key = strong.EventKey
					strong.Aliases[0] = history.EventAlias{App: model.Codex, Scheme: "codex-response", Value: "codex|1|s|r1"}
					weak := codexPortWeakSeed(path, session, rawModel, 4, countAt, u)
					for _, w := range []*history.EventWrite{&strong, &weak} {
						w.Origins[0].ParserRevision = history.ParserRevision
					}
					switch mode {
					case "extra-origin":
						weak.Origins = append(weak.Origins, codexPortWeakSeed(path, session, rawModel, 6, countAt, u).Origins[0])
					case "changed-project":
						different := "C:/other"
						weak.ProjectKey = &different
					case "ccs":
						weak.Origins = append(weak.Origins, history.EventOrigin{Kind: "ccs_session", Key: "imported", App: model.Codex})
					}
					if mode != "upgrade-strong" {
						want = 2
					}
					seed = []history.EventWrite{strong, weak}
					rec.Stats.Events = 2
				}
				if _, err := db.WriteCollectedWithRegistrations(ctx, seed, nil, []history.SourceFileRecord{rec}); err != nil {
					t.Fatal(err)
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
			}
			opts := portReportOptions(data, []report.SourcePlan{{Agent: model.Codex, Root: source}})
			for round := range 4 {
				opts.Refresh = round == 3
				s := portService(t)
				got, err := s.Summary(ctx, opts)
				if err != nil || got.Totals.Requests != want || got.Totals.Tokens.Total().String() != fmt.Sprint(105*want) {
					t.Fatalf("round %d got %d requests / %s tokens, want %d / %d: %v", round, got.Totals.Requests, got.Totals.Tokens.Total().String(), want, 105*want, err)
				}
				if want == 1 {
					portAssertBuckets(t, got.Totals.Tokens, model.TokenCounts{Input: 70, Output: 5, CacheRead: 20, CacheWrite: 10})
				}
				if want == 2 && !strings.Contains(strings.Join(got.Warnings, " "), "额度通知") {
					t.Fatalf("ambiguous evidence not disclosed: %v", got.Warnings)
				}
				s.Release(got.QueryID)
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				db, err := history.Open(ctx, filepath.Join(data, "history.db"))
				if err != nil {
					t.Fatal(err)
				}
				rows := codexPortReadRows(t, ctx, db)
				if len(rows) != int(want) || rows[0].ID != 1 || response != "" && (rows[0].RecordID == nil || *rows[0].RecordID != response) {
					t.Fatalf("round %d rows %+v", round, rows)
				}
				reg, err := db.SourceFile(ctx, key)
				n := uint64(1)
				if !cold {
					n++
				}
				if opts.Refresh {
					n++
				}
				if err != nil || reg.Observations != n || reg.Fingerprint != codexFileProof(info, body) || reg.ContextRevision != "7|codex-settings-v5" || (reg.Diagnostic != nil) != (want == 2) {
					t.Fatalf("round %d registration %+v / %v", round, reg, err)
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
			}
			backups, err := filepath.Glob(filepath.Join(data, "history.db.correction-backup-*"))
			wantBackup := 0
			if mode == "upgrade-strong" {
				wantBackup = 1
			}
			if err != nil || len(backups) != wantBackup {
				t.Fatalf("backup count %d want %d: %v", len(backups), wantBackup, err)
			}
			if mode == "upgrade-strong" {
				// A future count-only call uses the old weak alias independently.
				lines = append(lines, codexPortCount(countAt.Add(time.Hour), u, u))
				portWrite(t, path, string(codexPortJSONL(t, lines)))
				s := portService(t)
				got, err := s.Summary(ctx, opts)
				if err != nil || got.Totals.Requests != 2 || got.Totals.Tokens.Total().String() != "210" {
					t.Fatalf("subsequent count lost: %+v / %v", got.Totals, err)
				}
				s.Release(got.QueryID)
			}
		})
	}
}

func codexPortReadRows(t *testing.T, ctx context.Context, db *history.DB) []history.Row {
	t.Helper()
	s, err := db.ReadSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var result []history.Row
	if err := s.ForEachRowBatchWindow(ctx, history.RowWindow{}, 8, func(rows []history.Row) error {
		result = append(result, rows...)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return result
}

// codex_request_identity_migration.rs covers identical old requests whose
// weak alias merged them but whose independent count-line origins survived.
func TestPortCodexLegacyMergedOriginsSplitIntoIndependentStrongRows(t *testing.T) {
	for _, n := range []int{2, 3} {
		t.Run(fmt.Sprintf("%d-old-origins", n), func(t *testing.T) {
			ctx := context.Background()
			root := testutil.RecycledTempDir(t)
			data, source := filepath.Join(root, "data"), filepath.Join(root, "sessions")
			path := filepath.Join(source, "rollout-merged.jsonl")
			at := time.Date(2026, 11, 7, 16, 0, 0, 0, time.UTC)
			const session, rawModel = "s", "gpt-5.1"
			usage := codexPortUsage{input: 1000, output: 100, write: 100, read: 600, total: 1100}
			lines := codexPortStart(at, session, rawModel)
			seeds := make([]history.EventWrite, 0, n)
			for i := range n {
				start := at.Add(time.Duration(i) * time.Second)
				count := start.Add(time.Millisecond)
				lines = append(lines, codexPortRecord(start, session, fmt.Sprintf("t%d", i+1), fmt.Sprintf("r%d", i+1), usage),
					codexPortCount(count, usage, usage))
				seeds = append(seeds, codexPortWeakSeed(path, session, rawModel, uint64(len(lines)-1), count, usage))
			}
			portWrite(t, path, string(codexPortJSONL(t, lines)))
			if err := os.MkdirAll(data, 0700); err != nil {
				t.Fatal(err)
			}
			db, err := history.Open(ctx, filepath.Join(data, "history.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			for _, seed := range seeds {
				if _, err := db.WriteCollected(ctx, []history.EventWrite{seed}, nil); err != nil {
					t.Fatal(err)
				}
			}
			before := codexPortReadRows(t, ctx, db)
			if len(before) != 1 || before[0].RecordID != nil {
				t.Fatalf("weak origins did not converge on one historical fact: %+v", before)
			}
			opts := portReportOptions(data, []report.SourcePlan{{Agent: model.Codex, Root: source}})
			for round := range 3 {
				if round == 2 { // a fresh service and an explicit rescan
					opts.Refresh = true
				}
				s := portService(t)
				got, err := s.Summary(ctx, opts)
				if err != nil || got.Totals.Requests != uint64(n) || got.Totals.Tokens.Total().String() != fmt.Sprint(1100*n) {
					t.Fatalf("round %d strong recovery totals %+v / %v", round, got.Totals, err)
				}
				s.Release(got.QueryID)
				rows := codexPortReadRows(t, ctx, db)
				if len(rows) != n || rows[0].ID != before[0].ID {
					t.Fatalf("round %d correction did not keep the original id while splitting: %+v", round, rows)
				}
				for i, row := range rows {
					tokens, err := row.TokensParsed()
					if err != nil || row.RecordID == nil || *row.RecordID != fmt.Sprintf("r%d", i+1) ||
						tokens != seeds[i].Tokens || row.TsNanos != 0 {
						t.Fatalf("round %d row %d has wrong native identity or bucket amounts: %+v / %v", round, i, row, err)
					}
				}
				reader, err := sqliteengine.OpenReadOnly(db.Path(), time.Second)
				if err != nil {
					t.Fatal(err)
				}
				provenance := sqlcgen.New(reader)
				for i, seed := range seeds {
					owner, err := provenance.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{
						Kind: "native_file", OriginKey: seed.EventKey,
					})
					if err != nil || owner != rows[i].ID {
						reader.Close()
						t.Fatalf("round %d old count origin %d belongs to %d rather than %d: %v", round, i, owner, rows[i].ID, err)
					}
				}
				if err := reader.Close(); err != nil {
					t.Fatal(err)
				}
				bak, err := filepath.Glob(db.Path() + ".correction-backup-*")
				if err != nil || len(bak) != 1 {
					t.Fatalf("round %d should leave precisely one correction backup: %v / %v", round, bak, err)
				}
			}
		})
	}
}

// The advancing turn ends the strong pairing window, but the old parser
// had used the exact same count line as its mirror. This exercises the
// preflight's within-batch donor detection using the real parser/writer.
func TestPortCodexTurnBoundaryKeepsStrongAndIndependentWeakFacts(t *testing.T) {
	for _, seed := range []bool{false, true} {
		t.Run(fmt.Sprintf("seed-old-weak=%t", seed), func(t *testing.T) {
			ctx := context.Background()
			root := testutil.RecycledTempDir(t)
			source, data := filepath.Join(root, "sessions"), filepath.Join(root, "data")
			path := filepath.Join(source, "rollout-boundary.jsonl")
			at := time.Date(2026, 11, 7, 16, 0, 0, 0, time.UTC)
			const session, rawModel = "s-boundary", "gpt-5.1"
			usage := codexPortUsage{input: 1000, output: 100, write: 100, read: 600, total: 1100}
			strongAt := at.Add(time.Second)
			countAt := at.Add(2100 * time.Millisecond)
			a := append(codexPortStart(at, session, rawModel),
				codexPortRecord(strongAt, session, "turn-1", "resp_synthetic_1", usage))
			both := append(a, codexPortMakeLine(at.Add(2*time.Second), "turn_context",
				map[string]any{"turn_id": "turn-2", "model": rawModel, "cwd": codexPortProject}), codexPortCount(countAt, usage, usage))
			portWrite(t, path, string(codexPortJSONL(t, a)))
			if err := os.MkdirAll(data, 0700); err != nil {
				t.Fatal(err)
			}
			db, err := history.Open(ctx, filepath.Join(data, "history.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			opts := portReportOptions(data, []report.SourcePlan{{Agent: model.Codex, Root: source}})
			s := portService(t)
			legacy := codexPortWeakSeed(path, session, rawModel, 4, countAt, usage)
			if seed {
				if _, err := db.WriteCollected(ctx, []history.EventWrite{legacy}, nil); err != nil {
					t.Fatal(err)
				}
			} else {
				first, err := s.Summary(ctx, opts)
				if err != nil || first.Totals.Requests != 1 || first.Totals.Tokens.Total().String() != "1100" {
					t.Fatalf("before appending independent count: %+v / %v", first.Totals, err)
				}
				s.Release(first.QueryID)
			}
			portWrite(t, path, string(codexPortJSONL(t, both)))
			for round := range 2 {
				got, err := s.Summary(ctx, opts)
				if err != nil || got.Totals.Requests != 2 || got.Totals.Tokens.Total().String() != "2200" {
					t.Fatalf("round %d same-bucket boundary swallowed or duplicated a request: %+v / %v", round, got.Totals, err)
				}
				s.Release(got.QueryID)
				rows := codexPortReadRows(t, ctx, db)
				if len(rows) != 2 || rows[0].ID != 1 || rows[0].RecordID == nil || *rows[0].RecordID != "resp_synthetic_1" ||
					rows[1].ID != 2 || rows[1].RecordID != nil || rows[1].EventKey != legacy.EventKey {
					t.Fatalf("round %d facts did not keep distinct identity spaces: %+v", round, rows)
				}
				opts.Refresh = true
			}
			paths, err := filepath.Glob(db.Path() + ".correction-backup-*")
			wantBackups := 0
			if seed {
				wantBackups = 1
			}
			if err != nil || len(paths) != wantBackups {
				t.Fatalf("only actual historical upgrade should back up: %v / %v", paths, err)
			}
		})
	}
}

// The weak pre-v2 correction proof is the exact immutable fact tuple. The
// archived file and physical line no longer match the old source position.
func TestPortCodexArchivedPathAndLineChangeCorrectsOnlyTheOldModel(t *testing.T) {
	ctx := context.Background()
	root := testutil.RecycledTempDir(t)
	archive, data := filepath.Join(root, "archived_sessions"), filepath.Join(root, "data")
	archived := filepath.Join(archive, "rollout-renamed.jsonl")
	original := filepath.Join(root, "sessions", "rollout-before-archive.jsonl")
	at := time.Date(2026, 10, 22, 8, 0, 2, 0, time.UTC)
	const session, oldModel, newModel = "archive-synthetic-session", "model-a", "model-b"
	usage := codexPortUsage{input: 100, output: 10, read: 20, total: 110}
	lines := append(codexPortStart(at, session, oldModel),
		codexPortMakeLine(at, "event_msg", map[string]any{"type": "thread_settings_applied",
			"thread_settings": map[string]any{"model": newModel, "service_tier": "priority", "reasoning_effort": "high"}}),
		codexPortCount(at, usage, usage))
	archivedBytes := append([]byte("\n\n"), codexPortJSONL(t, lines)...)
	portWrite(t, archived, string(archivedBytes))
	if err := os.MkdirAll(data, 0700); err != nil {
		t.Fatal(err)
	}
	db, err := history.Open(ctx, filepath.Join(data, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	previous := codexPortWeakSeed(original, session, oldModel, 3, at, usage)
	if _, err := db.WriteCollected(ctx, []history.EventWrite{previous}, nil); err != nil {
		t.Fatal(err)
	}
	handle, err := sqliteengine.OpenReadWrite(db.Path(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handle.ExecContext(ctx, "UPDATE usage_events SET parser_revision=1 WHERE id=1"); err != nil {
		handle.Close()
		t.Fatal(err)
	}
	if err := handle.Close(); err != nil {
		t.Fatal(err)
	}
	p, err := codex.Parse(bytes.NewReader(archivedBytes), archived)
	if err != nil || len(p.Events) != 1 || p.Events[0].Line != 5 || p.Events[0].Model != newModel ||
		p.Events[0].SourcePath != archived {
		t.Fatalf("archive fixture did not prove separate path+line/new model: %+v / %v", p.Events, err)
	}
	s := portService(t)
	opts := portReportOptions(data, []report.SourcePlan{{Agent: model.Codex, Root: archive}})
	summary, err := s.Summary(ctx, opts)
	if err != nil || summary.Totals.Requests != 1 || summary.Totals.Tokens.Total().String() != "110" {
		t.Fatalf("archived same fact counted twice or discarded: %+v / %v", summary.Totals, err)
	}
	s.Release(summary.QueryID)
	rows := codexPortReadRows(t, ctx, db)
	if len(rows) != 1 || rows[0].ID != 1 || rows[0].EventKey != previous.EventKey || rows[0].ModelRaw != newModel ||
		rows[0].ModelIdentity != modelid.IdentityKey(newModel) || rows[0].ParserRevision != history.ParserRevision {
		t.Fatalf("model-only correction overrode the historical physical identity: %+v", rows)
	}
	if rows[0].SpeedTier != "Fast" || rows[0].ReasoningEffort != "high" {
		t.Fatalf("archived request did not receive settings during model correction: %+v", rows[0])
	}
	read, err := sqliteengine.OpenReadOnly(db.Path(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	proofs := sqlcgen.New(read)
	for _, raw := range []string{oldModel, newModel} {
		key := sqlcgen.FindEventByAliasParams{App: model.Codex.String(), Scheme: "codex-usage", Value: session + "|" + raw + "|80|10|0|20"}
		if id, err := proofs.FindEventByAlias(ctx, key); err != nil || id != 1 {
			t.Fatalf("historical or newly verified model alias was lost: %d / %v", id, err)
		}
	}
	if n, err := db.Generation(ctx); err != nil || n != 2 {
		t.Fatalf("model correction should advance generation once: %v / %v", n, err)
	}
}

func TestCodexV12ReplaysSettingsWithoutChangingFacts(t *testing.T) {
	ctx := t.Context()
	root := testutil.RecycledTempDir(t)
	logs, data := filepath.Join(root, "logs"), filepath.Join(root, "data")
	opts := portReportOptions(data, []report.SourcePlan{{Agent: model.Codex, Root: logs}})
	at := time.Date(2026, 10, 7, 8, 0, 0, 0, time.UTC)
	u := codexPortUsage{input: 100, output: 10, read: 20, write: 5, total: 110}
	v := codexPortUsage{input: 22, output: 3, total: 25}
	lines := codexPortStart(at, "session", "gpt-5")
	lines = append(lines,
		codexPortMakeLine(at, "event_msg", map[string]any{"type": "thread_settings_applied", "thread_settings": map[string]any{"model": "gpt-5", "service_tier": "priority", "reasoning_effort": "xhigh"}}),
		codexPortRecord(at, "session", "t", "response", u), codexPortCount(at, u, u),
		codexPortMakeLine(at, "turn_context", map[string]any{"model": "gpt-5", "service_tier": "default", "effort": "persistent"}),
		codexPortCount(at.Add(time.Second), v, v))
	path := filepath.Join(logs, "rollout-original.jsonl")
	body := string(codexPortJSONL(t, lines))
	portWrite(t, path, body)
	var baseline report.SummaryReport
	var original []query.EventRow
	check := func(phase string) {
		t.Helper()
		s := portService(t)
		r, err := s.Summary(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		p, err := s.QueryEvents(ctx, r.QueryID, query.EventFilter{})
		s.Release(r.QueryID)
		if err != nil {
			t.Fatal(err)
		}
		if err = s.Close(); err != nil {
			t.Fatal(err)
		}
		if r.Totals.Requests != 2 || r.Totals.Tokens.Total().String() != "135" || p.Total != 2 || len(p.Rows) != 2 {
			t.Fatalf("%s: totals=%+v details=%d", phase, r.Totals, p.Total)
		}
		for i, want := range []model.RequestSettings{{SpeedTier: "Standard", ReasoningEffort: "persistent"}, {SpeedTier: "Fast", ReasoningEffort: "xhigh"}} {
			if p.Rows[i].RequestSettings != want {
				t.Fatalf("%s row %d: got %+v, want %+v", phase, i, p.Rows[i].RequestSettings, want)
			}
			p.Rows[i].Cursor = ""
		}
		if original == nil {
			baseline, original = r, p.Rows
		} else if !reflect.DeepEqual(r.Totals, baseline.Totals) || !reflect.DeepEqual(r.Groups, baseline.Groups) || !reflect.DeepEqual(original, p.Rows) {
			t.Fatalf("%s changed the original request rows or totals: %+v", phase, p.Rows)
		}
	}
	check("fresh")
	// Recreate v12 with exactly the same source fingerprint and usage.
	var initialGeneration int
	editPositionFixture(t, data, func(db *sql.DB) {
		if err := db.QueryRowContext(ctx, "SELECT value FROM history_meta WHERE key='generation'").Scan(&initialGeneration); err != nil {
			t.Fatal(err)
		}
		_, err := db.ExecContext(ctx, `ALTER TABLE usage_events DROP COLUMN speed_tier;
			ALTER TABLE usage_events DROP COLUMN reasoning_effort;
			ALTER TABLE usage_events DROP COLUMN effort_from_ccs;
			ALTER TABLE event_file_observations DROP COLUMN reasoning_effort;
			UPDATE usage_events SET parser_revision=2;
			UPDATE source_files SET context_revision='7|codex-quota-v4';
			CREATE TRIGGER interrupt_backfill BEFORE UPDATE OF context_revision ON source_files
			BEGIN SELECT RAISE(ABORT, 'interrupted backfill'); END;
			PRAGMA user_version=12;`)
		if err != nil {
			t.Fatal(err)
		}
	})
	interrupted := portService(t)
	if _, _, err := interrupted.CollectOnly(ctx, opts); err == nil || !strings.Contains(err.Error(), "interrupted backfill") {
		t.Fatalf("expected registration to fail, got %v", err)
	}
	if err := interrupted.Close(); err != nil {
		t.Fatal(err)
	}
	editPositionFixture(t, data, func(db *sql.DB) {
		var untouched int
		err := db.QueryRowContext(ctx, `SELECT count(*) FROM usage_events WHERE speed_tier='' AND reasoning_effort=''`).Scan(&untouched)
		if err != nil || untouched != 2 {
			t.Fatalf("interrupted backfill left %d untouched rows: %v", untouched, err)
		}
		if _, err := db.ExecContext(ctx, "DROP TRIGGER interrupt_backfill"); err != nil {
			t.Fatal(err)
		}
	})
	check("automatic backfill")
	if _, err := os.Stat(filepath.Join(data, "history.db.backup-v12")); err != nil {
		t.Fatal(err)
	}
	check("restart")
	editPositionFixture(t, data, func(db *sql.DB) {
		var generation, observations int
		err := db.QueryRowContext(ctx, `SELECT value, observations FROM history_meta, source_files WHERE key='generation'`).Scan(&generation, &observations)
		if err != nil || generation != initialGeneration+1 || observations != 2 {
			t.Fatalf("expected exactly one backfill after generation %d: gen=%d observations=%d err=%v", initialGeneration, generation, observations, err)
		}
		var preserved int
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM usage_events WHERE parser_revision=2").Scan(&preserved); err != nil || preserved != 2 {
			t.Fatalf("settings backfill replaced original observation metadata: preserved=%d err=%v", preserved, err)
		}
	})
	opts.Refresh = true
	check("forced rescan")
	portWrite(t, filepath.Join(logs, "rollout-z-copy.jsonl"), strings.ReplaceAll(body, "priority", "default"))
	check("conflicting copy")
	opts.SourcePlans = []report.SourcePlan{{Agent: model.Codex, Root: filepath.Join(root, "missing")}}
	check("source no longer available")
}

// codex_parse_revision.rs v2 collects unchanged bytes again because the
// parser context changed, not because mtime changed. One compaction and one
// in-place strong upgrade are applied exactly once.
func TestPortCodexUnchangedV2FingerprintReparsesOnceAndStrengthensExistingFact(t *testing.T) {
	ctx := context.Background()
	root := testutil.RecycledTempDir(t)
	source, data := filepath.Join(root, "sessions"), filepath.Join(root, "data")
	path := filepath.Join(source, "rollout-cp04.jsonl")
	at := time.Date(2026, 10, 22, 8, 0, 0, 0, time.UTC)
	const session, rawModel = "session-cp04", "gpt-5.6-sol"
	normal := codexPortUsage{input: 100, output: 10, read: 20, total: 110}
	compact := codexPortUsage{input: 200, output: 4, read: 100, total: 204}
	total := codexPortUsage{input: 300, output: 14, read: 120, total: 314}
	lines := append(codexPortStart(at, session, rawModel),
		codexPortRecord(at.Add(time.Second), session, "t1", "synthetic-normal", normal),
		codexPortCount(at.Add(2*time.Second), normal, normal),
		codexPortRecord(at.Add(3*time.Second), session, "t2", "synthetic-compaction", compact),
		codexPortCount(at.Add(4*time.Second), codexPortUsage{}, total))
	original := codexPortJSONL(t, lines)
	portWrite(t, path, string(original))
	if err := os.MkdirAll(data, 0700); err != nil {
		t.Fatal(err)
	}
	db, err := history.Open(ctx, filepath.Join(data, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	initial, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	legacy := codexPortWeakSeed(path, session, rawModel, 3, at.Add(2*time.Second), normal)
	key := history.SourceFileKey{App: model.Codex, Root: strings.ToLower(source), Path: strings.ToLower(path)}
	stamp := fmt.Sprintf("%d:%d", initial.Size(), initial.ModTime().UnixMilli())
	record := history.SourceFileRecord{Key: key, Fingerprint: stamp, SizeBytes: uint64(initial.Size()),
		MTimeMS: initial.ModTime().UnixMilli(), ContextRevision: "2|", Stats: history.SourceCollectStats{
			LinesSeen: 6, Events: 1, IgnoredTokenUsageRecord: 2, SkippedZeroUsage: 1,
		}}
	if _, err := db.WriteCollectedWithRegistrations(ctx, []history.EventWrite{legacy}, nil, []history.SourceFileRecord{record}); err != nil {
		t.Fatal(err)
	}
	if err := db.SetMeta(ctx, "parser_revision", "1"); err != nil {
		t.Fatal(err)
	}
	oldRows := codexPortReadRows(t, ctx, db)
	s := portService(t)
	opts := portReportOptions(data, []report.SourcePlan{{Agent: model.Codex, Root: source}})
	for round := range 2 {
		r, err := s.Summary(ctx, opts)
		if err != nil || r.Totals.Requests != 2 || r.Totals.Tokens.Input.String() != "180" ||
			r.Totals.Tokens.Output.String() != "14" || r.Totals.Tokens.CacheRead.String() != "120" {
			t.Fatalf("round %d unchanged-byte context refresh totals: %+v / %v", round, r.Totals, err)
		}
		s.Release(r.QueryID)
		rows := codexPortReadRows(t, ctx, db)
		if len(rows) != 2 || rows[0].ID != oldRows[0].ID || rows[0].RecordID == nil || *rows[0].RecordID != "synthetic-normal" ||
			rows[0].TsSeconds != at.Add(time.Second).Unix() || rows[1].RecordID == nil || *rows[1].RecordID != "synthetic-compaction" {
			t.Fatalf("round %d strong identity/mirror and compaction %+v", round, rows)
		}
		got, err := db.SourceFile(ctx, key)
		if err != nil || got.Observations != 2 || got.Fingerprint != codexFileProof(initial, original) || got.ContextRevision != fmt.Sprintf("%d|%s", report.ParseRulesRevision, codex.ParseRevision) ||
			got.Stats.Events != 2 {
			t.Fatalf("round %d source should be reparsed exactly once: %+v / %v", round, got, err)
		}
	}
	after, err := os.Stat(path)
	if err != nil || !after.ModTime().Equal(initial.ModTime()) || !bytes.Equal(goldenRead(t, path), original) {
		t.Fatalf("reparse touched synthetic source bytes or timestamp: %+v / %v", after, err)
	}
}

// Multiple strong requests in one turn or after notification/turn boundaries
// remain independent, even if all four buckets and source usage are equal.
func TestPortCodexMultipleStrongCallsOneTurnAndUnrelatedNotifications(t *testing.T) {
	at := time.Date(2026, 11, 7, 16, 0, 0, 0, time.UTC)
	usage := codexPortUsage{input: 1000, output: 100, write: 100, read: 600, total: 1100}
	const session, rawModel = "s", "gpt-5.1"
	lines := codexPortStart(at, session, rawModel)
	for i, turn := range []string{"tool-loop", "tool-loop", "new-turn"} {
		clock := at.Add(time.Duration(i) * time.Second)
		lines = append(lines, codexPortRecord(clock, session, turn, fmt.Sprintf("r%d", i+1), usage),
			codexPortMakeLine(clock, "event_msg", map[string]any{"type": "unrelated_notification"}),
			codexPortCount(clock.Add(time.Millisecond), usage, usage))
	}
	out, err := codex.Parse(bytes.NewReader(codexPortJSONL(t, lines)), "synthetic/rollout.jsonl")
	if err != nil || len(out.Events) != 3 {
		t.Fatalf("strong calls absorbed during pairing: %+v / %v", out, err)
	}
	for i, ev := range out.Events {
		if ev.CodexResponse == nil || ev.RecordID != fmt.Sprintf("r%d", i+1) || ev.Line != uint64(2+i*3) ||
			ev.TS != at.Add(time.Duration(i)*time.Second) || ev.CodexLegacyOrigin == nil || ev.TokenCounts().Total().String() != "1100" {
			t.Fatalf("strong call %d lost record, separate identity, or mirror: %+v", i, ev)
		}
	}
}
