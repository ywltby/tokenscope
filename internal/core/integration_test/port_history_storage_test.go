package integration_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func portOpenStorage(t *testing.T) (string, *history.DB) {
	t.Helper()
	path := filepath.Join(testutil.RecycledTempDir(t), "history.db")
	db, err := history.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return path, db
}

func portHistoryFact(key string, tokens model.TokenCounts) history.EventWrite {
	at := time.Date(2026, 7, 17, 8, 0, 0, 0, time.UTC)
	return history.EventWrite{EventKey: key, App: model.ClaudeCode, TS: at, ObservedAt: at, ModelRaw: "claude-sonnet-4-5",
		ModelIdentity: "claudesonnet45", Tokens: tokens, Precedence: history.NativeLog}
}

func portWriteHistory(t *testing.T, db *history.DB, rows ...history.EventWrite) history.WriteSummary {
	t.Helper()
	v, err := db.WriteCollected(context.Background(), rows, nil)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func portReadHistoryCounts(t *testing.T, path string, db *history.DB) (count, aliases, origins, generation uint64) {
	t.Helper()
	var err error
	generation, err = db.Generation(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	sql, err := sqliteengine.OpenReadOnly(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer sql.Close()
	err = sql.QueryRow(`SELECT (SELECT count(*) FROM usage_events), (SELECT count(*) FROM event_aliases),
		(SELECT count(*) FROM event_origins)`).Scan(&count, &aliases, &origins)
	if err != nil {
		t.Fatal(err)
	}
	return
}

func TestPortHistoryStorageWritePreservesFactsAndEvidence(t *testing.T) {
	const natKey = "native|session|record"
	native := func(key string) history.EventWrite {
		e := portHistoryFact(key, portTokens(10, 5, 1, 2))
		e.Origins = []history.EventOrigin{{Kind: "native", Key: "fixture-source#1", App: model.ClaudeCode, ParserRevision: 3}}
		e.Aliases = []history.EventAlias{{App: model.ClaudeCode, Scheme: "claude-message", Value: "s1|record"}}
		return e
	}
	amount, err := decimal.ParseInput("0.1234567890123456789")
	if err != nil {
		t.Fatal(err)
	}
	ccs := func(tokens model.TokenCounts) history.EventWrite {
		e := portHistoryFact("ccs|fixture", tokens)
		e.Precedence = history.CcsImport
		raw := "claude-sonnet-4-5"
		e.Aliases = native(natKey).Aliases
		e.Origins = []history.EventOrigin{{Kind: "ccs_request", Key: "fixture-ccs", App: model.ClaudeCode, ParserRevision: 3,
			SourceModelRaw: &raw, PricingModel: &raw, SourceCostUSD: &amount, TSPrecisionSeconds: true}}
		return e
	}
	t.Run("idempotent_rewrite_keeps_generation_stable", func(t *testing.T) {
		p, h := portOpenStorage(t)
		e := native(natKey)
		one, two := portWriteHistory(t, h, e), portWriteHistory(t, h, e)
		n, a, o, g := portReadHistoryCounts(t, p, h)
		if one.Inserted != 1 || one.OriginsAdded != 1 || two.Unchanged != 1 || two.Inserted != 0 || two.OriginsAdded != 0 ||
			n != 1 || a != 1 || o != 1 || g != 1 {
			t.Fatalf("writes %+v / %+v; data %d/%d/%d/%d", one, two, n, a, o, g)
		}
	})
	t.Run("terminal_value_update_keeps_single_event", func(t *testing.T) {
		p, h := portOpenStorage(t)
		e := native(natKey)
		portWriteHistory(t, h, e)
		later := e
		later.Tokens = portTokens(30, 9, 4, 6)
		later.ObservedAt = e.TS.Add(5 * time.Second)
		updated := portWriteHistory(t, h, later)
		older := e
		older.Tokens = portTokens(1, 1, 1, 1)
		stale := portWriteHistory(t, h, older)
		seen := portStorageEvent(t, h, 1)
		n, _, _, g := portReadHistoryCounts(t, p, h)
		if updated.Updated != 1 || updated.Inserted != 0 || stale.Stale != 1 || n != 1 || g != 2 ||
			!seen.TS.Equal(e.TS) || seen.TokenCounts() != later.Tokens {
			t.Fatalf("terminal=%+v stale=%+v row=%+v count=%d generation=%d", updated, stale, seen, n, g)
		}
	})
	t.Run("ccs_alias_merges_into_native_event_without_double_count", func(t *testing.T) {
		p, h := portOpenStorage(t)
		e := native(natKey)
		portWriteHistory(t, h, e)
		one := portWriteHistory(t, h, ccs(e.Tokens))
		_, _, _, before := portReadHistoryCounts(t, p, h)
		two := portWriteHistory(t, h, ccs(e.Tokens))
		n, a, o, g := portReadHistoryCounts(t, p, h)
		if one.Inserted != 0 || one.Unchanged != 1 || one.AliasesAdded != 0 || one.OriginsAdded != 1 || two.Unchanged != 1 ||
			two.OriginsAdded != 0 || n != 1 || a != 1 || o != 2 || before != 2 || g != before || portStorageEvent(t, h, 1).TokenCounts() != e.Tokens {
			t.Fatalf("union summary %+v then %+v counts=%d/%d/%d gen=%d/%d", one, two, n, a, o, before, g)
		}
		db, err := sqliteengine.OpenReadOnly(p, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var got string
		if err := db.QueryRow("SELECT source_cost_usd FROM event_origins WHERE origin_kind='ccs_request'").Scan(&got); err != nil || got != amount.String() {
			t.Fatalf("exact source amount=%q err=%v", got, err)
		}
	})
	t.Run("ccs_conflicting_usage_keeps_native_value", func(t *testing.T) {
		for _, ccsFirst := range []bool{false, true} {
			_, h := portOpenStorage(t)
			e := native(natKey)
			replayed := ccs(portTokens(999, 999, 0, 0))
			if ccsFirst {
				portWriteHistory(t, h, replayed)
				if got := portWriteHistory(t, h, e); got.Updated != 1 {
					t.Fatalf("native should win after CCS: %+v", got)
				}
			} else {
				portWriteHistory(t, h, e)
				if got := portWriteHistory(t, h, replayed); got.Conflicts != 1 || got.Updated != 0 {
					t.Fatalf("CCS conflict: %+v", got)
				}
			}
			if got := portStorageEvent(t, h, 1); got.TokenCounts() != e.Tokens {
				t.Fatalf("ccsFirst=%v facts=%+v", ccsFirst, got)
			}
			if n, err := h.EventCountOf(context.Background(), model.ClaudeCode); err != nil || n != 1 {
				t.Fatalf("count=%d %v", n, err)
			}
		}
	})
	t.Run("u64_boundary_values_roundtrip_and_overflow_errors", func(t *testing.T) {
		ctx := context.Background()
		p, h := portOpenStorage(t)
		portWriteHistory(t, h, portHistoryFact("max", portTokens(math.MaxUint64, 0, 0, 0)), portHistoryFact("one", portTokens(1, 0, 0, 0)))
		if got := portStorageEvent(t, h, 1); got.InputTokens != math.MaxUint64 {
			t.Fatalf("uint64 lost: %+v", got)
		}
		opts := portReportOptions(filepath.Dir(p), []report.SourcePlan{})
		s := portService(t)
		got, err := s.Summary(ctx, opts)
		if err != nil || got.Totals.Tokens.Input.String() != "18446744073709551616" || got.Totals.Requests != 2 {
			t.Fatalf("arbitrary-precision stored total=%+v err=%v", got.Totals, err)
		}
	})
	t.Run("concurrent_writers_do_not_duplicate_events", func(t *testing.T) {
		ctx := context.Background()
		p, h := portOpenStorage(t)
		peer, err := history.Open(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		defer peer.Close()
		release := make(chan struct{})
		errs := make(chan error, 2)
		var wg sync.WaitGroup
		for _, writer := range []*history.DB{h, peer} {
			wg.Go(func() {
				<-release
				for round := range 25 {
					var writes []history.EventWrite
					for i := range 10 {
						e := portHistoryFact(fmt.Sprintf("k%d", i), portTokens(10, 5, 1, 2))
						e.ObservedAt = e.TS.Add(time.Duration(round) * time.Nanosecond)
						writes = append(writes, e)
					}
					if _, err := writer.WriteCollected(ctx, writes, nil); err != nil {
						errs <- err
						return
					}
				}
			})
		}
		close(release)
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Error(err)
		}
		s := portService(t)
		got, err := s.Summary(ctx, portReportOptions(filepath.Dir(p), []report.SourcePlan{}))
		if err != nil || got.Totals.Requests != 10 {
			t.Fatalf("competing writes: %+v %v", got.Totals, err)
		}
		portAssertBuckets(t, got.Totals.Tokens, portTokens(100, 50, 10, 20))
	})
	t.Run("conflicting_identity_batch_rolls_back_everything", func(t *testing.T) {
		ctx := context.Background()
		p, h := portOpenStorage(t)
		a := native("a")
		b := native("b")
		b.Origins = []history.EventOrigin{{App: model.ClaudeCode, Kind: "native", Key: "fixture-b", ParserRevision: 3}}
		b.Aliases = []history.EventAlias{{App: model.ClaudeCode, Scheme: "claude-message", Value: "s1|other"}}
		portWriteHistory(t, h, a, b)
		n1, a1, o1, g1 := portReadHistoryCounts(t, p, h)
		conflict := portHistoryFact("conflict", portTokens(50, 1, 0, 0))
		conflict.Aliases = append(append([]history.EventAlias{}, a.Aliases...), b.Aliases...)
		fresh := portHistoryFact("fresh", portTokens(100, 1, 0, 0))
		if _, err := h.WriteCollected(ctx, []history.EventWrite{fresh, conflict}, nil); err == nil {
			t.Fatal("distinct persisted aliases were merged")
		}
		n2, a2, o2, g2 := portReadHistoryCounts(t, p, h)
		if n1 != 2 || n2 != n1 || a1 != a2 || o1 != o2 || g1 != g2 {
			t.Fatalf("failed batch changed persisted data %d/%d/%d/%d → %d/%d/%d/%d", n1, a1, o1, g1, n2, a2, o2, g2)
		}
	})
	t.Run("missing_source_keeps_usage_and_records_state", func(t *testing.T) {
		ctx := context.Background()
		p, h := portOpenStorage(t)
		e := native(natKey)
		portWriteHistory(t, h, e)
		stamp := timeutil.FormatTimestampUTC(e.TS)
		base := filepath.Join(filepath.Dir(p), "fixture-only")
		key := history.SourceFileKey{App: model.ClaudeCode, Root: base, Path: filepath.Join(base, "unopened.jsonl")}
		rec := history.SourceFileRecord{Key: key, Fingerprint: "100:200", SizeBytes: 100, MTimeMS: 200, ContextRevision: "test", LastSuccessUTC: &stamp,
			Stats: history.SourceCollectStats{LinesSeen: 7, BadLines: 1, Events: 3}}
		if err := h.TouchSourceFile(ctx, rec); err != nil {
			t.Fatal(err)
		}
		if got, err := h.MarkSourcesMissing(ctx, []history.SourceFileKey{key}); err != nil || got != 1 {
			t.Fatalf("missing result %d %v", got, err)
		}
		missing, err := h.SourceFile(ctx, key)
		if err != nil || missing.State != "missing" || missing.LastSuccessUTC == nil || *missing.LastSuccessUTC != stamp ||
			portStorageEvent(t, h, 1).TokenCounts() != e.Tokens {
			t.Fatalf("missing source=%+v %v", missing, err)
		}
		rec.Fingerprint, rec.SizeBytes = "300:400", 300
		if err := h.TouchSourceFile(ctx, rec); err != nil {
			t.Fatal(err)
		}
		if got, err := h.SourceFile(ctx, key); err != nil || got.State != "present" || got.Fingerprint != "300:400" {
			t.Fatalf("restore=%+v %v", got, err)
		}
	})
}

func portStorageEvent(t *testing.T, db *history.DB, id int64) model.UsageEvent {
	t.Helper()
	ctx := context.Background()
	s, err := db.ReadSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rows, err := s.FetchQueryEvents(ctx, []int64{id})
	if err != nil || len(rows) != 1 {
		t.Fatalf("project stored record %d: %+v %v", id, rows, err)
	}
	return rows[0].Event
}

func TestPortHistoryStorageN18PersistedNullsAndMigrations(t *testing.T) {
	copySplit := func() model.TokenCounts {
		x := portTokens(10, 5, 9, 2)
		x.CacheWriteSplitKnown, x.CacheWrite5m, x.CacheWrite1h = true, 4, 5
		return x
	}
	t.Run("n18_known_split_persists_and_roundtrips_exactly", func(t *testing.T) {
		ctx := context.Background()
		p, h := portOpenStorage(t)
		want := copySplit()
		if write := portWriteHistory(t, h, portHistoryFact("split", want)); write.Inserted != 1 {
			t.Fatalf("split insert=%+v", write)
		}
		if err := h.Close(); err != nil {
			t.Fatal(err)
		}
		h, err := history.Open(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		if got := portStorageEvent(t, h, 1); got.TokenCounts() != want {
			t.Fatalf("split=%+v want=%+v", got, want)
		}
		assertPortSplitColumns(t, p, "4", "5", true)
	})
	t.Run("n18_unknown_split_stays_null_and_never_becomes_zero", func(t *testing.T) {
		p, h := portOpenStorage(t)
		portWriteHistory(t, h, portHistoryFact("unknown", portTokens(10, 5, 9, 2)))
		assertPortSplitColumns(t, p, "", "", false)
	})
	t.Run("n18_reparse_fills_split_when_source_still_readable", func(t *testing.T) {
		_, h := portOpenStorage(t)
		e := portHistoryFact("reparse", portTokens(10, 5, 9, 2))
		portWriteHistory(t, h, e)
		e.Tokens = copySplit()
		once := portWriteHistory(t, h, e)
		twice := portWriteHistory(t, h, e)
		if once.Updated != 1 || once.Inserted != 0 || twice.Unchanged != 1 || portStorageEvent(t, h, 1).TokenCounts() != e.Tokens {
			t.Fatalf("split backfill %+v then %+v", once, twice)
		}
	})
	t.Run("n18_v4_database_migrates_and_keeps_facts_with_unknown_split", func(t *testing.T) {
		ctx := context.Background()
		p, h := portOpenStorage(t)
		portWriteHistory(t, h, portHistoryFact("downgrade", copySplit()))
		if err := h.Close(); err != nil {
			t.Fatal(err)
		}
		raw, err := sqliteengine.OpenReadWrite(p, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, err = raw.Exec(`ALTER TABLE usage_events DROP COLUMN cache_write_5m;
			ALTER TABLE usage_events DROP COLUMN cache_write_1h;
			ALTER TABLE usage_events DROP COLUMN speed_tier;
			ALTER TABLE usage_events DROP COLUMN reasoning_effort;
			ALTER TABLE usage_events DROP COLUMN effort_from_ccs;
			ALTER TABLE event_file_observations DROP COLUMN reasoning_effort;
			PRAGMA user_version=4;`)
		if closeErr := raw.Close(); err != nil || closeErr != nil {
			t.Fatal(errors.Join(err, closeErr))
		}
		h, err = history.Open(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		want := portTokens(10, 5, 9, 2)
		if got := portStorageEvent(t, h, 1); got.TokenCounts() != want {
			t.Fatalf("v4 drifted %+v", got)
		}
		assertPortSplitColumns(t, p, "", "", false)
	})
	t.Run("n18_split_sum_must_equal_cache_write_or_writes_fail", func(t *testing.T) {
		ctx := context.Background()
		p, h := portOpenStorage(t)
		bad := copySplit()
		bad.CacheWrite++
		if _, err := h.WriteCollected(ctx, []history.EventWrite{portHistoryFact("valid", portTokens(1, 1, 0, 0)), portHistoryFact("bad", bad)}, nil); err == nil ||
			!strings.Contains(err.Error(), "不一致") {
			t.Fatalf("inconsistent split allowed: %v", err)
		}
		if n, _, _, g := portReadHistoryCounts(t, p, h); n != 0 || g != 0 {
			t.Fatalf("partial write n=%d g=%d", n, g)
		}
	})
}

func assertPortSplitColumns(t *testing.T, path, short, long string, known bool) {
	t.Helper()
	db, err := sqliteengine.OpenReadOnly(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s, l := sql.NullString{}, sql.NullString{}
	var rev int
	if err := db.QueryRow("SELECT cache_write_5m, cache_write_1h, parser_revision FROM usage_events WHERE id=1").Scan(&s, &l, &rev); err != nil ||
		s.Valid != known || l.Valid != known || s.String != short || l.String != long || rev < 3 {
		t.Fatalf("split storage=%+v/%+v rev=%d err=%v", s, l, rev, err)
	}
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != history.SchemaVersion {
		t.Fatalf("history schema after reopen: %d %v", version, err)
	}
}
