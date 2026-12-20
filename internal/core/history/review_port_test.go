package history

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestPortImportReviewEvidenceOnlyContributesZeroNetTokens(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	stamp := time.Date(2026, 7, 17, 15, 0, 0, 0, time.UTC)
	first := ccsBatchTestEvent("ccs|claude|proxy|p1", "first", stamp, 100, "sess|m1")
	first.Precedence, first.Tokens.Output, first.Origins = NativeLog, 30, nil
	if got, err := db.WriteCollected(ctx, []EventWrite{first}, nil); err != nil || got.Inserted != 1 {
		t.Fatalf("native write=%+v, %v", got, err)
	}
	next := first
	next.EventKey = "ccs|claude|proxy|p2"
	next.Origins = []EventOrigin{{App: model.ClaudeCode, Kind: "ccs", Key: next.EventKey, ParserRevision: 1, TSPrecisionSeconds: true}}
	if r, err := db.WriteCollected(ctx, []EventWrite{next}, nil); err != nil || r.Inserted != 0 || r.OriginsAdded != 1 ||
		!r.InsertedTokens.Total().IsZero() {
		t.Fatalf("evidence-only import counted old fact tokens: %+v, %v", r, err)
	}
}

func TestPortImportReviewUpgradeV2BackfillsReplayIdentityTerminalTimeAndDailyKey(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, "history.db")
	ctx := t.Context()
	db := openMigrationFixture(t, path)
	if _, err := db.ExecContext(ctx, schemaV1+schemaV2+"PRAGMA user_version=2"); err != nil {
		t.Fatal(err)
	}
	codexAt := time.Date(2026, 7, 17, 15, 0, 0, 0, time.UTC)
	claudeAt := codexAt.Add(100 * time.Second)
	codexKey, claudeKey := "native|codex|/logs/a.jsonl|0|fp", "native|claude|/logs/c.jsonl|0|fp"
	const insertEvent = "INSERT INTO usage_events(event_key,app,ts_seconds,ts_nanos,model_raw,model_identity,identity_revision,session_id,record_id,input_tokens,output_tokens,cache_write_tokens,cache_read_tokens,origin_rank,observed_at_utc,observed_at_seconds,observed_at_nanos,parser_revision) VALUES(?,?,?,0,?,?,1,?,?,?,?,'0','0',1,'2026-10-10T00:00:00Z',1792000000,0,1)"
	if _, err := db.ExecContext(ctx, insertEvent, codexKey, model.Codex.String(), codexAt.Unix(), "gpt-5.6-sol", "gpt56sol", "sess-1", nil, "100", "30"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, insertEvent, claudeKey, model.ClaudeCode.String(), claudeAt.Unix(), "claude-opus-5-5", "claudeopus55", "sess-C", "m1", "10", "5"); err != nil {
		t.Fatal(err)
	}
	for _, zone := range []string{"UTC", "Asia/Shanghai"} {
		if _, err := db.ExecContext(ctx, "INSERT INTO ccs_daily_usage(logical_source,day,source_tz,app,provider_id,model,request_model,pricing_model,request_count,input_tokens,output_tokens,cache_write_tokens,cache_read_tokens,input_semantics,source_cost_usd,revision) VALUES('ccs','2026-06-01',?,'claude-code','p1','claude-opus-5-5','','',10,'1000','200','0','0',2,'1.5',1)", zone); err != nil {
			t.Fatal(err)
		}
	}
	closeFixture(t, db)
	h, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	assertFixtureVersion(t, h.db, SchemaVersion)
	rollups, err := h.DailyRollups(ctx, nil)
	if err != nil || len(rollups) != 1 || rollups[0].SourceTZ != "UTC" || rollups[0].RequestCount != 10 || rollups[0].SourceCostUSD == nil || rollups[0].SourceCostUSD.String() != "1.5" {
		t.Fatalf("logical rollup key did not retain exactly first historic zone row: %+v, %v", rollups, err)
	}
	project, claudeSession, claudeRecord, codexSession := "C:/synthetic", "sess-C", "m1", "sess-1"
	claude := EventWrite{EventKey: claudeKey, App: model.ClaudeCode, TS: claudeAt, ObservedAt: claudeAt, ModelRaw: "claude-opus-5-5", ModelIdentity: "claudeopus55", SessionID: &claudeSession, RecordID: &claudeRecord, ProjectKey: &project,
		Tokens: model.TokenCounts{Input: 10, Output: 20}, Precedence: NativeLog, Aliases: []EventAlias{{App: model.ClaudeCode, Scheme: "claude-message", Value: "sess-C|m1"}}}
	if r, err := h.WriteCollected(ctx, []EventWrite{claude}, nil); err != nil || r.Updated != 1 || r.Inserted != 0 {
		t.Fatalf("true same-time terminal value treated as stale after upgrade: %+v, %v", r, err)
	}
	codex := EventWrite{EventKey: "native|codex|/archive/a.jsonl|0|fp", App: model.Codex, TS: codexAt, ObservedAt: codexAt, ModelRaw: "gpt-5.6-sol", ModelIdentity: "gpt56sol", SessionID: &codexSession, ProjectKey: &project,
		Tokens: model.TokenCounts{Input: 100, Output: 30}, Precedence: NativeLog, Aliases: []EventAlias{{App: model.Codex, Scheme: "codex-usage", Value: "sess-1|gpt-5.6-sol|100|30|0|0"}}}
	if r, err := h.WriteCollected(ctx, []EventWrite{codex}, nil); err != nil || r.Inserted != 0 {
		t.Fatalf("moved archive Codex did not match backfilled identity: %+v, %v", r, err)
	}
	var facts, output, aliases int
	if err := h.reader.QueryRowContext(ctx, "SELECT COUNT(*), SUM(CAST(output_tokens AS INTEGER)), (SELECT COUNT(*) FROM event_aliases) FROM usage_events").Scan(&facts, &output, &aliases); err != nil || facts != 2 || output != 50 || aliases != 2 {
		t.Fatalf("unexpected multiplicity/totals after v2 correction: facts=%d output=%d aliases=%d error=%v", facts, output, aliases, err)
	}
}

func TestPortImportReviewLegacyMarkerAndFactsRollbackTogether(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	stamp := time.Date(2026, 7, 17, 15, 0, 0, 0, time.UTC)
	valid := make([]EventWrite, 500)
	for i := range valid {
		valid[i] = ccsBatchTestEvent(fmt.Sprintf("legacy|%d", i), fmt.Sprintf("origin-%d", i), stamp, 100, fmt.Sprintf("sess|row-%d", i))
	}
	bad := ccsBatchTestEvent("legacy|bad", "origin-bad", stamp, 200, "sess|bad")
	bad.ModelRaw = ""
	if _, applied, err := db.ApplyLegacy(ctx, append(slices.Clone(valid), bad)); err == nil || applied {
		t.Fatalf("invalid final record should fail the entire legacy write: applied=%v error=%v", applied, err)
	}
	q := sqlcgen.New(db.reader)
	if _, err := q.GetMeta(ctx, legacyMigrationKey); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("failure wrote marker: %v", err)
	}
	if g, err := db.Generation(ctx); err != nil || g != 0 || ccsAuditShape(t, ctx, db) != [4]int{} {
		t.Fatalf("failure wrote facts/evidence or generation: %v, %v", g, err)
	}
	if summary, applied, err := db.ApplyLegacy(ctx, valid); err != nil || !applied || summary.Inserted != 500 {
		t.Fatalf("valid retry did not apply exactly once: %+v / %v / %v", summary, applied, err)
	}
	if marker, err := q.GetMeta(ctx, legacyMigrationKey); err != nil || marker != "done" {
		t.Fatalf("valid retry failed to atomically write marker: %q / %v", marker, err)
	}
}

func TestPortImportReviewPreviewSharesUpdatedFactAcrossAliasesAndKeepsNetInsertsOnly(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	stamp := time.Date(2026, 7, 17, 15, 0, 0, 0, time.UTC)
	a := ccsBatchTestEvent("ccs|claude|proxy|p1", "first", stamp, 100, "sess|a", "sess|b")
	a.Tokens.Output = 10
	b := ccsBatchTestEvent("ccs|claude|proxy|p2", "next", stamp.Add(time.Second), 100, "sess|a")
	b.Tokens.Output = 20
	c := ccsBatchTestEvent("ccs|claude|proxy|p3", "last", stamp.Add(2*time.Second), 100, "sess|a", "sess|b")
	c.Tokens.Output = 30
	old := ccsBatchTestEvent("ccs|claude|proxy|p4", "prior", stamp, 100, "sess|b")
	old.Tokens.Output = 99
	writes := []EventWrite{a, b, c, old}
	classes, err := db.ClassifyImport(ctx, writes, nil)
	if err != nil || !slices.Equal(classes.Events, []WriteClass{Insert, Update, Update, Stale}) {
		t.Fatalf("batch preview split alias identities or invented a later winner: %+v / %v", classes, err)
	}
	if before := ccsAuditShape(t, ctx, db); before != [4]int{} || classes.Generation != 0 {
		t.Fatalf("preview wrote facts/evidence/audit: %+v / %v", classes, before)
	}
	report, err := db.ApplyImportBatch(ctx, writes, nil, KeepExisting, newRollupTestRun(), &classes.Generation)
	if err != nil || report.Events.Inserted != 1 || report.Events.Updated != 2 || report.Events.Stale != 1 ||
		report.Events.InsertedTokens.Input.String() != "100" || report.Events.InsertedTokens.Output.String() != "10" {
		t.Fatalf("commit did not match preview or improperly reported net tokens: %+v / %v", report, err)
	}
	q := sqlcgen.New(db.reader)
	final, err := q.GetEvent(ctx, 1)
	if err != nil || final.EventKey != a.EventKey || final.OutputTokens != "30" ||
		ccsAuditShape(t, ctx, db) != [4]int{1, 4, 0, 1} {
		t.Fatalf("one underlying final fact and its four source records were not retained: %+v / %v", final, err)
	}
	var auditedOutput string
	if err := db.reader.QueryRowContext(ctx, "SELECT net_output_tokens FROM import_runs WHERE id=?", report.RunID).Scan(&auditedOutput); err != nil || auditedOutput != "10" {
		t.Fatalf("audit net tokens should describe inserts, not final updated facts: %q / %v", auditedOutput, err)
	}
}

func TestPortImportReviewOriginIdentityIsKindAndKeyAndRejectsCrossFactRebinding(t *testing.T) {
	for _, preexisting := range []bool{false, true} {
		t.Run(fmt.Sprintf("existing=%t", preexisting), func(t *testing.T) {
			db, ctx := openFixtureHistory(t)
			stamp := time.Date(2026, 9, 15, 8, 0, 0, 0, time.UTC)
			a := ccsBatchTestEvent("fact-a", "shared-key", stamp, 10, "sess|a")
			b := ccsBatchTestEvent("fact-b", "shared-key", stamp, 20, "sess|b")
			a.Origins[0].Kind = "native_file"
			want := []WriteClass{Insert, Insert}
			if preexisting {
				bareA, bareB := a, b
				bareA.Origins, bareB.Origins = nil, nil
				if _, err := db.WriteCollected(ctx, []EventWrite{bareA, bareB}, nil); err != nil {
					t.Fatal(err)
				}
				want = []WriteClass{Unchanged, Unchanged}
			}
			preview, err := db.ClassifyImport(ctx, []EventWrite{a, b}, nil)
			if err != nil || !slices.Equal(preview.Events, want) {
				t.Fatalf("same key in separate origin namespaces was collapsed: %+v / %v", preview, err)
			}
			out, err := db.ApplyImportBatch(ctx, []EventWrite{a, b}, nil, KeepExisting, newRollupTestRun(), &preview.Generation)
			if err != nil || out.Events.OriginsAdded != 2 || ccsAuditShape(t, ctx, db) != [4]int{2, 2, 0, 1} {
				t.Fatalf("independent valid tuple proofs did not commit: %+v / %v", out, err)
			}
			q := sqlcgen.New(db.reader)
			for i, key := range []EventOrigin{a.Origins[0], b.Origins[0]} {
				if id, err := q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: key.Kind, OriginKey: key.Key}); err != nil || id != int64(i+1) {
					t.Fatalf("exact tuple %v attached to %d, want %d: %v", key, id, i+1, err)
				}
			}
			aliasOnly := a
			aliasOnly.Aliases = b.Aliases
			if _, err := db.ClassifyImport(ctx, []EventWrite{aliasOnly}, nil); err == nil ||
				err.Error() != "身份冲突：多个身份分别指向不同事件" {
				t.Fatalf("alias-only conflict should not be ascribed to source-record evidence: %v", err)
			}
			a.Origins = b.Origins
			wouldInsert := ccsBatchTestEvent("would-be-new", "would-be-origin", stamp.Add(time.Hour), 17, "sess|new")
			invalid := []EventWrite{wouldInsert, a}
			const originConflict = "来源记录冲突：o|ccs_request|shared-key 已绑定其他事实，提交将整批失败"
			if p, err := db.ClassifyImport(ctx, invalid, nil); err == nil || err.Error() != originConflict {
				t.Fatalf("preview did not identify the exact rejected origin binding: %+v / %v", p, err)
			} else {
				t.Logf("preview rejected cross-fact origin binding: %v", err)
			}
			if out, err := db.ApplyImportBatch(ctx, invalid, nil, KeepExisting, newRollupTestRun(), &out.GenerationAfter); err == nil {
				t.Fatalf("commit permitted rebinding origin from B to A: %+v", out)
			} else {
				t.Logf("commit rejected cross-fact origin binding: %v", err)
			}
			if shape := ccsAuditShape(t, ctx, db); shape != [4]int{2, 2, 0, 1} {
				t.Fatalf("failed origin transfer committed a prefix or audit: %v", shape)
			}
			if gen, err := db.Generation(ctx); err != nil || gen != out.GenerationAfter {
				t.Fatalf("failed origin transfer advanced generation: %d / %v", gen, err)
			}
		})
	}
}

func TestPortHistoryOverlapNativeAndCCSAliasUnionIndependentOfImportOrder(t *testing.T) {
	stamp := time.Date(2026, 9, 15, 8, 0, 0, 0, time.UTC)
	type visible struct {
		input, output string
		authority     int64
		project       string
	}
	var facts [2][]visible
	for i, ccsFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("ccs-first=%t", ccsFirst), func(t *testing.T) {
			db, ctx := openFixtureHistory(t)
			// Request 1 and request 2 deliberately have the very same instant,
			// session, model and token vector. Only their proven IDs differ.
			project := "C:/synthetic/project"
			native := []EventWrite{
				ccsBatchTestEvent("native-one", "native-proof-one", stamp, 100, "sess|m1"),
				ccsBatchTestEvent("native-two", "native-proof-two", stamp, 100, "sess|m2"),
			}
			for j := range native {
				native[j].Precedence = NativeLog
				native[j].Tokens.Output = 10
				native[j].ProjectKey = &project
				native[j].Origins[0].Kind = "native_file"
			}
			ccs := []EventWrite{
				ccsBatchTestEvent("ccs-two", "import-proof-two", stamp, 100, "sess|m2"),
				ccsBatchTestEvent("ccs-three", "import-proof-three", stamp.Add(time.Hour), 300, "sess|m9"),
			}
			ccs[0].Tokens.Output, ccs[1].Tokens.Output = 10, 30
			collect := func() {
				t.Helper()
				if _, err := db.WriteCollected(ctx, native, nil); err != nil {
					t.Fatal(err)
				}
			}
			importCCS := func(writes []EventWrite, wantInsert uint64) {
				t.Helper()
				p, err := db.ClassifyImport(ctx, writes, nil)
				if err != nil || slices.Contains(p.Events, OverlapCandidate) {
					t.Fatalf("proved aliases unexpectedly became a speculative overlap: %+v / %v", p, err)
				}
				out, err := db.ApplyImportBatch(ctx, writes, nil, KeepExisting, newRollupTestRun(), &p.Generation)
				if err != nil || out.Events.Inserted != wantInsert {
					t.Fatalf("union import inserted %d, want %d: %+v / %v", out.Events.Inserted, wantInsert, out, err)
				}
			}
			if ccsFirst {
				importCCS(ccs, 2)
				collect()
			} else {
				collect()
				importCCS(ccs, 1)
			}
			// A later CCS conflict must not override the confirmed native
			// request, even when CCS provided its first persisted representation.
			later := ccsBatchTestEvent("ccs-conflicting-two", "ccs-conflicting-origin-two", stamp.Add(time.Minute), 999, "sess|m2")
			later.Tokens.Output = 999
			p, err := db.ClassifyImport(ctx, []EventWrite{later}, nil)
			if err != nil || !slices.Equal(p.Events, []WriteClass{Conflict}) {
				t.Fatalf("native confirmation did not become authoritative: %+v / %v", p, err)
			}
			committed, err := db.ApplyImportBatch(ctx, []EventWrite{later}, nil, KeepExisting, newRollupTestRun(), &p.Generation)
			if err != nil || committed.Events.Conflicts != 1 {
				t.Fatalf("commit overrode native with a later conflicting CCS record: %+v / %v", committed, err)
			}
			importCCS(ccs, 0)
			s, err := db.ReadSnapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if err := s.ForEachRowBatchWindow(ctx, RowWindow{}, 8, func(rows []Row) error {
				for _, row := range rows {
					project := model.UnknownProject
					if row.ProjectKey != nil {
						project = *row.ProjectKey
					}
					facts[i] = append(facts[i], visible{row.InputTokens, row.OutputTokens, row.OriginRank, project})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
	want := []visible{{"100", "10", 1, "C:/synthetic/project"}, {"100", "10", 1, "C:/synthetic/project"},
		{"300", "30", 0, model.UnknownProject}}
	if !reflect.DeepEqual(facts[0], want) || !reflect.DeepEqual(facts[1], want) {
		t.Fatalf("independent alias union, final groups and exact four bucket totals differ by import order: %v / %v", facts[0], facts[1])
	}
}
