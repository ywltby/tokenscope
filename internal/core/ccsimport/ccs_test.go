package ccsimport

import (
	"bytes"
	"context"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func testRequestWrites(t *testing.T, p *ImportPreview, rows []rawRequest) []history.EventWrite {
	t.Helper()
	writes, err := stageRequests(t.Context(), nil, p, rows)
	if err != nil {
		t.Fatal(err)
	}
	return writes
}

func TestInvalidProxyCannotClaimSession(t *testing.T) {
	valid := requestTestRaw("valid", "proxy", 1800000100)
	donor := requestTestRaw("session:two", "session_log", 1800000100)
	donor.SessionID = requestTestPtr("s")
	noID, badSemantics := valid, valid
	noID.RequestID = requestTestPtr("")
	badSemantics.RequestID = requestTestPtr("bad")
	badSemantics.InputTokenSemantics = 3
	for _, invalid := range []rawRequest{noID, badSemantics} {
		for _, rows := range [][]rawRequest{{invalid, donor}, {invalid, valid, donor}} {
			var preview ImportPreview
			writes := testRequestWrites(t, &preview, rows)
			if preview.RequestsRejected != 1 || preview.RequestsSkippedDuplicateOfProxy != uint64(len(rows)-2) ||
				len(writes) != 1 || len(writes[0].Aliases) != 1 || writes[0].Aliases[0].Value != "s|two" {
				t.Errorf("preview=%+v writes=%+v", preview, writes)
			}
		}
	}
}

func TestCCSRejectsInvalidEventsBeforeMatching(t *testing.T) {
	p := requestTestRaw("good", "proxy", 1800000100)
	p.Model = "unknown"
	d := requestTestRaw("session:one", "session_log", p.CreatedAt)
	d.SessionID = requestTestPtr("s")
	badProxy, badDonor := p, d
	badProxy.RequestID, badProxy.Model = requestTestPtr("bad"), "-_."
	badDonor.Model = "-"
	overflow, large := p, d
	overflow.InputTokens, overflow.OutputTokens = math.MaxInt64, math.MaxInt64
	large.InputTokens, large.OutputTokens, large.CacheReadTokens = math.MaxInt64, math.MaxInt64, 0
	overflow.CacheReadTokens, overflow.CacheCreationTokens = 0, 2
	for _, tc := range []struct {
		name        string
		rows        []rawRequest
		skipped     uint64
		wantAliases int
	}{
		{"donor", []rawRequest{p, badDonor}, 0, 0},
		{"proxy", []rawRequest{badProxy, d}, 0, 1},
		{"fallback", []rawRequest{badProxy, p, d}, 1, 1},
		{"overflow", []rawRequest{overflow, large}, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var preview ImportPreview
			writes := testRequestWrites(t, &preview, tc.rows)
			if preview.RequestsRejected != 1 || len(preview.RejectedReasons) != 1 ||
				preview.RequestsSkippedDuplicateOfProxy != tc.skipped || len(writes) != 1 ||
				len(writes[0].Aliases) != tc.wantAliases || history.ValidateEventWrite(writes[0]) != nil {
				t.Fatalf("rejected=%d skipped=%d reasons=%v writes=%+v", preview.RequestsRejected,
					preview.RequestsSkippedDuplicateOfProxy, preview.RejectedReasons, writes)
			}
		})
	}
}

func TestCCSProxyDonationCandidateIdentity(t *testing.T) {
	ctx := t.Context()
	db, err := history.Open(ctx, filepath.Join(testutil.RecycledTempDir(t), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, session := range []string{"x", "x|y"} {
		matching := requestTestRaw("matching", "proxy", 1800000100)
		matching.SessionID = &session
		donor := requestTestRaw("session:two", "session_log", 1800000100)
		donor.SessionID = &session
		other := requestTestRaw("other", "proxy", 1800000101)
		other.SessionID = requestTestPtr("z")
		prefix := requestTestRaw("session:one", "proxy", 1800000101)
		prefix.SessionID = &session
		missing := prefix
		missing.SessionID = nil
		for _, conflict := range []rawRequest{other, prefix, missing} {
			writes := testRequestWrites(t, &ImportPreview{}, []rawRequest{conflict, donor})
			if _, err := db.ClassifyImport(ctx, writes, nil); err == nil || !strings.Contains(err.Error(), "身份冲突") {
				t.Errorf("expected first import to reject conflicting donation %+v, got %v", writes, err)
			}
			for _, rows := range [][]rawRequest{{conflict, matching, donor}, {matching, conflict, donor}} {
				writes := testRequestWrites(t, &ImportPreview{}, rows)
				if len(writes) != 2 {
					t.Fatalf("got %d writes, want 2", len(writes))
				}
				for _, write := range writes {
					if strings.HasSuffix(write.EventKey, "|matching") && (len(write.Aliases) != 1 || write.Aliases[0].Value != model.IdentityPair(session, "two")) {
						t.Errorf("expected alias on compatible proxy, got %+v", writes)
					}
				}
				if _, err := db.ClassifyImport(ctx, writes, nil); err != nil {
					t.Error(err)
				}
			}
		}
	}
}

func TestCCSReimportEnrichesOnlyTheMatchedClaudeRequest(t *testing.T) {
	ctx := t.Context()
	root := testutil.RecycledTempDir(t)
	src := ccsImportFixture(t, ctx, root)
	db, err := history.Open(ctx, filepath.Join(root, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	importer := NewImporter(db)
	apply := func(insert, update uint64, effort string) {
		t.Helper()
		p, err := importer.Preview(ctx, src, PreviewOptions{MaxSourceBytes: 2 << 20, SourceDayTimezone: "UTC"})
		if err != nil || p.RequestsImportable != 1 || p.RequestsSkippedOtherApp != 1 || p.WouldInsert != insert || p.WouldUpdate != update {
			t.Fatalf("preview %+v / %v", p, err)
		}
		report, err := importer.Commit(ctx, p.PlanID, history.KeepExisting, false)
		if err != nil || report.RequestsInserted != insert || report.RequestsUpdated != update {
			t.Fatalf("commit %+v / %v", report, err)
		}
		s, err := db.ReadSnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		var rows []history.Row
		err = s.ForEachRowBatchWindow(ctx, history.RowWindow{}, 8, func(rs []history.Row) error { rows = append(rows, rs...); return nil })
		if err != nil || len(rows) != 1 || rows[0].SpeedTier != "" || rows[0].ReasoningEffort != effort || rows[0].InputTokens != "3" || rows[0].OutputTokens != "7" {
			t.Fatalf("stored %+v / %v", rows, err)
		}
	}
	apply(1, 0, "")
	edit := func(stmt string) {
		conn, err := sqliteengine.OpenReadWrite(src, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if _, err = conn.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	edit(`ALTER TABLE proxy_request_logs ADD COLUMN reasoning_effort TEXT;
		ALTER TABLE proxy_request_logs ADD COLUMN pricing_tier TEXT;
		UPDATE proxy_request_logs SET pricing_tier='fast,long_context',reasoning_effort='xhigh';
		UPDATE proxy_request_logs SET reasoning_effort=NULL WHERE data_source='proxy';`)
	apply(0, 1, "xhigh")
	apply(0, 0, "xhigh")
	edit(`UPDATE proxy_request_logs SET reasoning_effort='low',pricing_tier='peak';`)
	apply(0, 0, "xhigh")
	edit(`UPDATE proxy_request_logs SET reasoning_effort=X'FF',pricing_tier=42;`)
	apply(0, 0, "xhigh")
}

func TestCCSAndNativeSettingsInEitherOrder(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		nativeFirst, conflict bool
	}{
		{"native-first", true, false}, {"ccs-first", false, false},
		{"native-conflict", true, true}, {"ccs-conflict", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			root := testutil.RecycledTempDir(t)
			src := ccsImportFixture(t, ctx, root)
			conn, err := sqliteengine.OpenReadWrite(src, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			readerExec(t, conn, "ALTER TABLE proxy_request_logs ADD COLUMN reasoning_effort TEXT",
				"UPDATE proxy_request_logs SET reasoning_effort=CASE WHEN data_source='proxy' THEN 'medium' ELSE 'low' END")
			if tc.conflict {
				readerExec(t, conn, "UPDATE proxy_request_logs SET output_tokens=8")
			}
			readerClose(t, conn)
			db, err := history.Open(ctx, filepath.Join(root, "history.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			importer := NewImporter(db)
			reimport := func() {
				t.Helper()
				p, err := importer.Preview(ctx, src, PreviewOptions{MaxSourceBytes: 2 << 20, SourceDayTimezone: "UTC"})
				if err != nil {
					t.Fatal(err)
				}
				r, err := importer.Commit(ctx, p.PlanID, history.KeepExisting, false)
				if err != nil || r.RequestsInserted != p.WouldInsert || r.RequestsUpdated != p.WouldUpdate {
					t.Fatalf("preview %+v, commit %+v, err %v", p, r, err)
				}
			}
			e := model.UsageEvent{Agent: model.ClaudeCode, Model: "sample-model", SessionID: "session-id", RecordID: "message-id",
				TS: time.Unix(1800000000, 0).UTC(), InputTokens: 3, OutputTokens: 7, SourcePath: "c:/synthetic.jsonl", Line: 1}
			key := e.NativeSourceKey()
			native := func(effort string) {
				t.Helper()
				w := history.EventWrite{App: e.Agent, EventKey: key, SessionID: &e.SessionID, RecordID: &e.RecordID, TS: e.TS, ObservedAt: e.TS,
					ModelRaw: e.Model, ModelIdentity: "samplemodel", Tokens: e.TokenCounts(), Precedence: history.NativeLog,
					Aliases:         []history.EventAlias{{App: e.Agent, Scheme: "claude-message", Value: model.IdentityPair(e.SessionID, e.RecordID)}},
					Origins:         []history.EventOrigin{{Kind: "native_file", Key: key, App: e.Agent, ParserRevision: history.ParserRevision}},
					RequestSettings: model.RequestSettings{SpeedTier: "Fast", ReasoningEffort: effort}}
				if _, err := db.WriteCollected(ctx, []history.EventWrite{w}, nil); err != nil {
					t.Fatal(err)
				}
			}
			check := func(effort string, ccs int64) {
				t.Helper()
				s, err := db.ReadSnapshot(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				var rows []history.Row
				err = s.ForEachRowBatchWindow(ctx, history.RowWindow{}, 8, func(rs []history.Row) error { rows = append(rows, rs...); return nil })
				if err != nil || len(rows) != 1 || rows[0].SpeedTier != "Fast" || rows[0].ReasoningEffort != effort || rows[0].EffortFromCcs != ccs ||
					rows[0].InputTokens != "3" || rows[0].OutputTokens != "7" || rows[0].TsSeconds != e.TS.Unix() || rows[0].OriginRank != int64(history.NativeLog) {
					t.Fatalf("want Fast, %q and origin %d, got %+v / %v", effort, ccs, rows, err)
				}
			}
			if tc.nativeFirst {
				native("")
				reimport()
			} else {
				reimport()
				native("")
			}
			if tc.conflict {
				check("", 0)
			} else {
				check("medium", 1)
			}
			native("max")
			reimport()
			check("max", 0)
		})
	}
}

func TestCCSPreviewCommitDiscardBindsGenerationAndTransfersAlias(t *testing.T) {
	ctx := context.Background()
	root := testutil.RecycledTempDir(t)
	source := ccsImportFixture(t, ctx, root)
	beforeSource, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	h, err := history.Open(ctx, filepath.Join(root, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	i := NewImporter(h)
	now := time.Date(2026, 4, 3, 12, 0, 0, 123, time.UTC)
	i.now = func() time.Time { return now }
	opts := PreviewOptions{MaxSourceBytes: 2 << 20, SourceDayTimezone: "UTC"}
	p, err := i.Preview(ctx, source, opts)
	if err != nil {
		t.Fatal(err)
	}
	if p.RequestsTotal != 4 || p.RequestsImportable != 1 || p.RequestsSkippedOtherApp != 1 || p.RequestsSkippedDuplicateOfProxy != 1 || p.RequestsRejected != 1 ||
		p.WouldInsert != 1 || p.NetNewTokens.Input.String() != "3" || p.RollupsNew != 1 || p.SourceSchema != "ccs-user-version-24" || p.RecordsWithoutProject != 1 {
		t.Fatalf("preview=%+v", p)
	}
	if p.SnapshotStartedUTC != "2026-04-03T12:00:00.000000123Z" || p.ExpiresInSeconds != 600 {
		t.Fatalf("preview snapshot boundary=%s TTL=%d", p.SnapshotStartedUTC, p.ExpiresInSeconds)
	}
	if !i.Discard(p.PlanID) || i.Discard(p.PlanID) {
		t.Fatal("cancel did not consume the single preview")
	}
	if _, err := i.Commit(ctx, p.PlanID, history.KeepExisting, false); err == nil {
		t.Fatal("discarded plan committed")
	}
	p, err = i.Preview(ctx, source, opts)
	if err != nil {
		t.Fatal(err)
	}
	report, err := i.Commit(ctx, p.PlanID, history.KeepExisting, false)
	if err != nil || report.RequestsInserted != 1 || report.RollupsSnapshotted != 1 || report.NetNewTokens.Input.String() != "3" || report.GenerationAfter != p.HistoryGeneration+1 {
		t.Fatalf("commit=%+v, err=%v", report, err)
	}
	if _, err := i.Commit(ctx, p.PlanID, history.KeepExisting, false); err == nil {
		t.Fatal("committed preview was consumed more than once")
	}
	r, err := h.DailyRollups(ctx, nil)
	if err != nil || len(r) != 1 || r[0].SourceCostUSD == nil || r[0].SourceCostUSD.String() != "0.1234567890123456789" || !r[0].BoundaryKnown || r[0].ImportAt == nil || !r[0].ImportAt.Equal(now) {
		t.Fatalf("stored rollup=%+v, err=%v", r, err)
	}
	stamp := time.Unix(1800000100, 0).UTC()
	probe := history.EventWrite{EventKey: "future-native", App: model.ClaudeCode, TS: stamp, ObservedAt: stamp, ModelRaw: "sample-model", ModelIdentity: "samplemodel",
		Tokens: model.TokenCounts{Input: 3, Output: 7}, Precedence: history.NativeLog, Aliases: []history.EventAlias{{App: model.ClaudeCode, Scheme: "claude-message", Value: "session-id|message-id"}}}
	if class, err := h.ClassifyWrite(ctx, probe); err != nil || class != history.Update {
		t.Fatalf("native alias missing after proxy/session reconciliation: %s, %v", class, err)
	}
	p, err = i.Preview(ctx, source, opts)
	if err != nil || p.WouldUnchanged != 1 || p.RollupsUnchanged != 1 {
		t.Fatalf("repeat preview=%+v, err=%v", p, err)
	}
	if _, err := h.WriteCollected(ctx, []history.EventWrite{probe}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := i.Commit(ctx, p.PlanID, history.KeepExisting, false); err == nil || !strings.Contains(err.Error(), "generation") {
		t.Fatalf("stale preview accepted: %v", err)
	}
	if data, err := os.ReadFile(source); err != nil || !bytes.Equal(beforeSource, data) {
		t.Fatalf("CCS changed source main file, err=%v", err)
	}
	if _, err := os.Stat(source + "-shm"); !os.IsNotExist(err) {
		t.Fatalf("CCS left a source SHM: %v", err)
	}
}

func TestCCSPlanExpiryConsumesPlanWithoutWriting(t *testing.T) {
	ctx := context.Background()
	root := testutil.RecycledTempDir(t)
	source := ccsImportFixture(t, ctx, root)
	h, err := history.Open(ctx, filepath.Join(root, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	i := NewImporter(h)
	now := time.Now()
	i.now = func() time.Time { return now }
	p, err := i.Preview(ctx, source, PreviewOptions{MaxSourceBytes: 2 << 20, SourceDayTimezone: "UTC"})
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(10*time.Minute + time.Nanosecond)
	if _, err := i.Commit(ctx, p.PlanID, history.KeepExisting, false); err == nil || !strings.Contains(err.Error(), "过期") || i.Discard(p.PlanID) {
		t.Fatalf("expired preview not consumed: %v", err)
	}
	if generation, err := h.Generation(ctx); err != nil || generation != p.HistoryGeneration {
		t.Fatalf("expired preview advanced history: %d, %v", generation, err)
	}
}

func TestCCSOverlapRequiresExplicitConfirmationAndNoSpeculativeMerge(t *testing.T) {
	ctx := context.Background()
	root := testutil.RecycledTempDir(t)
	source := ccsImportFixture(t, ctx, root)
	// Leave a proxy row unable to inherit a native session alias.
	db, err := sqliteengine.OpenReadWrite(source, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(ctx, `DELETE FROM proxy_request_logs WHERE data_source='session_log'`)
	closeErr := db.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("prepare source: %v, %v", err, closeErr)
	}
	h, err := history.Open(ctx, filepath.Join(root, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	stamp := time.Unix(1800000100, 0).UTC()
	w := history.EventWrite{EventKey: "independent-native", App: model.ClaudeCode, TS: stamp, ObservedAt: stamp, ModelRaw: "sample-model",
		ModelIdentity: "samplemodel", Tokens: model.TokenCounts{Input: 3, Output: 7}, Precedence: history.NativeLog}
	if _, err := h.WriteCollected(ctx, []history.EventWrite{w}, nil); err != nil {
		t.Fatal(err)
	}
	i := NewImporter(h)
	opts := PreviewOptions{MaxSourceBytes: 2 << 20, SourceDayTimezone: "UTC"}
	p, err := i.Preview(ctx, source, opts)
	if err != nil || !p.OverlapUnresolved || p.WouldOverlap != 1 || p.WouldInsert != 0 || len(p.OverlapExamples) != 1 {
		t.Fatalf("overlap preview=%+v, %v", p, err)
	}
	if _, err := i.Commit(ctx, p.PlanID, history.KeepExisting, false); err == nil || !strings.Contains(err.Error(), "重叠候选") {
		t.Fatalf("without explicit acknowledgement: %v", err)
	}
	p, err = i.Preview(ctx, source, opts)
	if err != nil {
		t.Fatal(err)
	}
	report, err := i.Commit(ctx, p.PlanID, history.KeepExisting, true)
	if err != nil || report.RequestsInserted != 1 || report.RequestsOverlap != 1 || report.NetNewTokens.Input.String() != "3" {
		t.Fatalf("confirmed independent fact=%+v, %v", report, err)
	}
}

func TestCCSCoverageComparesRequestsAndAllBucketsIndependently(t *testing.T) {
	from := func(i, o, w, r uint64) model.BigTokenCounts {
		return (model.TokenCounts{Input: i, Output: o, CacheWrite: w, CacheRead: r}).ToBig()
	}
	r := from(10, 20, 30, 40)
	for _, tc := range []struct {
		name     string
		count    uint64
		detail   model.BigTokenCounts
		want     CoverageClass
		conflict CoverageConflict
	}{
		{"equal prefers detail", 4, r, CoverageDetailCovers, ""},
		{"detail exceeds all buckets", 5, from(11, 21, 31, 41), CoverageDetailCovers, ""},
		{"rollup supplies one bucket", 4, from(10, 20, 30, 39), CoverageRollupSupplements, ""},
		{"rollup supplies requests", 3, r, CoverageRollupSupplements, ""},
		{"crossed buckets even on equal sum", 4, from(11, 19, 30, 40), CoverageUnresolved, CrossedTokenBuckets},
		{"more requests with fewer tokens", 5, from(10, 20, 30, 39), CoverageUnresolved, OpposedRequestsTokens},
		{"fewer requests with more tokens", 3, from(10, 20, 31, 40), CoverageUnresolved, OpposedRequestsTokens},
	} {
		if got, conflict := ClassifyCoverage(tc.count, tc.detail, 4, r); got != tc.want || conflict != tc.conflict {
			t.Errorf("%s: coverage=(%v,%v), want=(%v,%v)", tc.name, got, conflict, tc.want, tc.conflict)
		}
	}
}

func ccsImportFixture(t *testing.T, ctx context.Context, root string) string {
	t.Helper()
	path := filepath.Join(root, "synthetic-ccs.db")
	db, err := sqliteengine.OpenReadWrite(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	statements := []string{
		`PRAGMA user_version=24`,
		`CREATE TABLE proxy_request_logs(request_id TEXT, app_type TEXT, model TEXT, input_tokens INTEGER, output_tokens INTEGER, cache_read_tokens INTEGER, cache_creation_tokens INTEGER, created_at INTEGER, data_source TEXT, input_token_semantics INTEGER, session_id TEXT, status_code INTEGER, total_cost_usd TEXT)`,
		`CREATE TABLE usage_daily_rollups(date TEXT, app_type TEXT, provider_id TEXT, model TEXT, request_count INTEGER, input_tokens INTEGER, output_tokens INTEGER, cache_read_tokens INTEGER, cache_creation_tokens INTEGER, input_token_semantics INTEGER, total_cost_usd TEXT)`,
		`INSERT INTO proxy_request_logs VALUES('proxy-id','claude','sample-model',3,7,0,0,1800000100,'proxy',0,NULL,200,'0.1234567890123456789'),
			('session:message-id','claude','sample-model',3,7,0,0,1800000000,'session_log',0,'session-id',200,NULL),
			('not-imported','codex','sample-model',3,7,0,0,1800000000,'codex_session',0,NULL,200,NULL),
			('rejected','claude','sample-model',-3,7,0,0,1800000100,'proxy',0,NULL,500,NULL)`,
		`INSERT INTO usage_daily_rollups VALUES('2026-03-11','claude','provider','sample-model',2,20,30,10,5,0,'0.1234567890123456789')`,
		`PRAGMA wal_checkpoint(TRUNCATE)`,
	}
	for _, sql := range statements {
		if _, err := db.ExecContext(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	return path
}
