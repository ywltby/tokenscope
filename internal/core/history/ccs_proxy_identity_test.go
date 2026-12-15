package history

import (
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
)

func proxyDonationForKey(key, session string, aliases ...string) EventWrite {
	proxy := ccsBatchTestEvent(key, key, time.Unix(1700000000, 0).UTC(), 130, aliases...)
	proxy.SessionID = &session
	return proxy
}

func donorReading(session, message string, line uint64) EventWrite {
	event := model.UsageEvent{Agent: model.ClaudeCode, SessionID: session, RecordID: message, Model: "synthetic",
		SourcePath: "dir/fixture.jsonl", Line: line, TS: time.Unix(1700000000, int64(line)).UTC(), InputTokens: 110 + 20*line}
	key := event.NativeSourceKey()
	write := ccsBatchTestEvent(key, key, event.TS, event.InputTokens, model.IdentityPair(session, message))
	write.SessionID, write.RecordID, write.Precedence = &event.SessionID, &event.RecordID, NativeLog
	write.Origins[0].Kind, write.Origins[0].TSPrecisionSeconds = "native_file", false
	return write
}

func checkRejectedDonation(t *testing.T, db *DB, proxy EventWrite) {
	t.Helper()
	ctx := t.Context()
	before, shape := rollupTestGeneration(t, ctx, db), ccsAuditShape(t, ctx, db)
	writes := []EventWrite{proxy}
	if _, err := db.ClassifyImport(ctx, writes, nil); err == nil || !strings.Contains(err.Error(), "身份冲突") {
		t.Errorf("preview %v: %v", proxy.Aliases, err)
	}
	if _, err := db.ApplyImportBatch(ctx, writes, nil, KeepExisting, newRollupTestRun(), nil); err == nil || !strings.Contains(err.Error(), "身份冲突") {
		t.Errorf("commit %v: %v", proxy.Aliases, err)
	}
	if rollupTestGeneration(t, ctx, db) != before || ccsAuditShape(t, ctx, db) != shape {
		t.Fatal("rejected donation changed history")
	}
}

func TestProxyDonationRequiresBothSourcesForDeclaration(t *testing.T) {
	ctx := t.Context()
	db := openRollupTestHistory(t, ctx)
	a := proxyDonationForKey("ccs|claude|proxy|a", "s", "s|x")
	b := proxyDonationForKey("ccs|claude|proxy|session:x", "s", "s|x")
	id := "x"
	b.RecordID = &id
	for _, w := range []*EventWrite{&a, &b} {
		w.Origins[0].SourceModelRaw = &w.ModelRaw
		w.Origins[0].CCSSuccessfulProxy = true
	}
	if _, err := db.ApplyImportBatch(ctx, []EventWrite{a}, nil, KeepExisting, newRollupTestRun(), nil); err != nil {
		t.Fatal(err)
	}
	checkRejectedDonation(t, db, b)
	a.Aliases = nil
	writes := []EventWrite{b, a}
	for range 2 {
		p, err := db.ClassifyImport(ctx, writes, nil)
		if err != nil || p.Events[0] != Insert || p.Events[1] != Unchanged {
			t.Fatalf("repeated preview: %+v %v", p, err)
		}
	}
}

func TestProxyDonationFirstImport(t *testing.T) {
	for _, session := range []string{"s", "s|msg"} {
		t.Run(session, func(t *testing.T) {
			db := openRollupTestHistory(t, t.Context())
			checkRejectedDonation(t, db, proxyDonationForKey("ccs|claude|proxy|first", "x", model.IdentityPair(session, "2")))
		})
	}
}

func TestProxyDonationAfterNativeCompletion(t *testing.T) {
	const key = "ccs|claude|proxy|completed"
	for _, session := range []string{"s", "s|msg", "x"} {
		t.Run(session, func(t *testing.T) {
			ctx := t.Context()
			db := openRollupTestHistory(t, ctx)
			original := []EventWrite{proxyDonationForKey(key, "x", "x|old3")}
			if _, err := db.ApplyImportBatch(ctx, original, nil, KeepExisting, newRollupTestRun(), nil); err != nil {
				t.Fatal(err)
			}
			if _, err := db.WriteCollected(ctx, []EventWrite{donorReading("x", "old3", 1)}, nil); err != nil {
				t.Fatal(err)
			}
			preview, err := db.ClassifyImport(ctx, original, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.ApplyImportBatch(ctx, original, nil, KeepExisting, newRollupTestRun(), &preview.Generation); err != nil {
				t.Fatal(err)
			}
			if shape := ccsAuditShape(t, ctx, db); shape != [4]int{1, 2, 0, 2} {
				t.Fatalf("exact replay changed facts: %v", shape)
			}
			checkRejectedDonation(t, db, proxyDonationForKey(key, session, model.IdentityPair(session, "2")))
		})
	}
}

func TestProxyDonationLegacyConflict(t *testing.T) {
	for _, session := range []string{"s", "s|m"} {
		for _, mode := range []string{"single", "stream"} {
			t.Run(session+"/"+mode, func(t *testing.T) {
				ctx := t.Context()
				db := openRollupTestHistory(t, ctx)
				const key = "ccs|claude|proxy|legacy-ordinary"
				proxy := proxyDonationForKey(key, "x")
				if _, err := db.ApplyImportBatch(ctx, []EventWrite{proxy}, nil, KeepExisting, newRollupTestRun(), nil); err != nil {
					t.Fatal(err)
				}
				queries := sqlcgen.New(db.db)
				id, err := queries.FindEventByKey(ctx, proxy.EventKey)
				if err != nil {
					t.Fatal(err)
				}
				alias := model.IdentityPair(session, "2")
				if added, err := queries.AddAlias(ctx, sqlcgen.AddAliasParams{EventID: id, App: proxy.App.String(), Scheme: "claude-message", Value: alias, CreatedGeneration: 1}); err != nil || added != 1 {
					t.Fatalf("seed legacy donation: %d, %v", added, err)
				}
				checkRejectedDonation(t, db, proxyDonationForKey(key, session, alias))
				native := donorReading(session, "2", 1)
				if mode == "stream" {
					terminal := donorReading(session, "2", 2)
					terminal.ClaudeObservations = []EventWrite{native}
					native = terminal
				}
				for range 2 {
					if _, err := db.WriteCollected(ctx, []EventWrite{native}, nil); err != nil {
						t.Fatal(err)
					}
					prior, err := queries.GetEvent(ctx, id)
					if err != nil || !rowContentEqual(Row(prior), proxy) || prior.OriginRank != int64(CcsImport) {
						t.Fatalf("overwritten proxy: %+v, %v", prior, err)
					}
					rows, _, err := readHits(ctx, queries, native)
					if err != nil || len(rows) != 1 || rows[0].ID == id || !rowContentEqual(rows[0], native) || ccsAuditShape(t, ctx, db)[0] != 2 {
						t.Fatalf("expected independent native terminal: %+v, %v", rows, err)
					}
				}
			})
		}
	}
}

func TestProxyDonationAllowsExactReplayAndDifferentMessage(t *testing.T) {
	ctx := t.Context()
	db := openRollupTestHistory(t, ctx)
	first := proxyDonationForKey("ccs|claude|proxy|same-session-first", "s", "s|1")
	if _, err := db.ApplyImportBatch(ctx, []EventWrite{first}, nil, KeepExisting, newRollupTestRun(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ApplyImportBatch(ctx, []EventWrite{first}, nil, KeepExisting, newRollupTestRun(), nil); err != nil {
		t.Fatalf("exact replay failed: %v", err)
	}
	second := proxyDonationForKey("ccs|claude|proxy|same-session-second", "s", "s|2")
	if _, err := db.ApplyImportBatch(ctx, []EventWrite{second}, nil, KeepExisting, newRollupTestRun(), nil); err != nil {
		t.Fatalf("distinct message in same session failed: %v", err)
	}
	if got := ccsAuditShape(t, ctx, db)[0]; got != 2 {
		t.Fatalf("usage events=%d, want 2", got)
	}
}
