package history

import (
	"testing"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
)

func TestNativeWinnerCanConfirmExactCachedPayload(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	cache := codexModelWrite("legacy-cache|codex|old|0", "sample")
	cache.Origins[0].Kind = "legacy_cache"
	if _, _, err := db.ApplyLegacy(ctx, []EventWrite{cache}); err != nil {
		t.Fatal(err)
	}
	w := codexModelWrite("", "sample")
	e := positionedUsage(w.App, w.TS, w.ModelRaw, w.SessionID, w.RecordID, w.Tokens)
	e.SourcePath = "dir/z.jsonl"
	w.EventKey = e.NativeSourceKey()
	w.Origins[0].Key = w.EventKey
	out, err := db.WriteCollected(ctx, []EventWrite{w}, nil)
	if err != nil || len(out.UnprovenNative) != 0 || out.OriginsAdded != 1 || out.Updated+out.Inserted != 0 {
		t.Fatalf("identical native read must confirm cache, got %+v / %v", out, err)
	}
	q := sqlcgen.New(db.reader)
	if r, err := q.GetEvent(ctx, 1); err != nil || r.EventKey != cache.EventKey {
		t.Fatalf("cache anchor changed: %+v / %v", r, err)
	}
}

func TestClaudeLegacyFingerprintKeepsStoredWinner(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	w := claudeStreamWrite(t, "a\x1fb", 1)
	w.Aliases = w.Aliases[:1]
	e, ok := claudeRead(w)
	if !ok {
		t.Fatal("invalid observation")
	}
	e.SourcePath = "dir/z.jsonl"
	seed := w
	seed.EventKey = e.LegacyNativeSourceKey()
	seed.Origins = []EventOrigin{{Kind: "native_file", Key: seed.EventKey, App: w.App}}
	if _, err := db.WriteCollected(ctx, []EventWrite{seed}, nil); err != nil {
		t.Fatal(err)
	}
	for pass := range 2 {
		got, err := db.WriteCollected(ctx, []EventWrite{w}, nil)
		if err != nil || got.UnprovenClaude != 0 || got.Stale != 1 {
			t.Fatalf("pass %d: %+v, %v", pass, got, err)
		}
	}
}

func TestLegacyFingerprintAliasReplay(t *testing.T) {
	for _, app := range []model.AgentKind{model.Codex, model.WorkBuddy, model.WorkBuddyAI, model.ClaudeCode} {
		t.Run(app.String(), func(t *testing.T) {
			db, ctx := openFixtureHistory(t)
			observation := func(first, second string, line uint64) (EventWrite, string) {
				w := codexModelWrite("", "sample")
				w.App = app
				w.SessionID, w.RecordID = &first, &second
				if app == model.Codex {
					w = codexModelWrite("", first)
					w.SessionID = &second
				}
				e := positionedUsage(app, w.TS, w.ModelRaw, w.SessionID, w.RecordID, w.Tokens)
				e.SourcePath, e.Line = "dir/raw.jsonl", line
				w.EventKey = e.NativeSourceKey()
				w.Origins[0].App, w.Origins[0].Key = app, w.EventKey
				scheme, value, _ := e.NativeIdentity()
				if app == model.Codex {
					scheme, value = "codex-usage", model.CodexUsageAlias(second, first, w.Tokens)
				}
				w.Aliases[0] = EventAlias{App: app, Scheme: scheme, Value: value}
				return w, e.LegacyNativeSourceKey()
			}
			a, key := observation("a\x1fb", "c", 1)
			b, other := observation("a", "b\x1fc", 1)
			if key != other || a.EventKey == b.EventKey {
				t.Fatal("fixture must collide only on the old wire")
			}
			// Prior collectors retained both aliases, except Claude which
			// rejected the second observation. The original position is shared.
			seed := a
			seed.EventKey = key
			seed.Origins = []EventOrigin{{Kind: "native_file", Key: key, App: app}}
			if app != model.ClaudeCode {
				seed.Aliases = []EventAlias{a.Aliases[0], b.Aliases[0]}
			}
			if _, err := db.WriteCollected(ctx, []EventWrite{seed}, nil); err != nil {
				t.Fatal(err)
			}
			b, _ = observation("a", "b\x1fc", 2)
			q := sqlcgen.New(db.reader)
			for pass := range 2 {
				got, err := db.WriteCollected(ctx, []EventWrite{a, b}, nil)
				if err != nil || got.UnprovenClaude != 0 || len(got.UnprovenNative) != 0 || got.Inserted != uint64(1-pass) {
					t.Fatalf("pass %d: %+v, %v", pass, got, err)
				}
				for i, v := range []EventWrite{a, b} {
					alias := v.Aliases[0]
					id, err := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: app.String(), Scheme: alias.Scheme, Value: alias.Value})
					if err != nil || id != int64(i+1) {
						t.Fatalf("alias %q points to %d, %v", alias.Value, id, err)
					}
				}
				if app != model.ClaudeCode && len(codexBackups(t, db)) != 1 {
					t.Fatal("expected one backup before splitting the old aliases")
				}
			}
		})
	}
}

func TestAmbiguousPairWithoutPriorEvidenceAvoidsRepeatedBackups(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	w := codexModelWrite("", "b|c")
	session := "a"
	w.SessionID = &session
	w.Aliases[0].Value = model.CodexUsageAlias(session, w.ModelRaw, w.Tokens)
	e := positionedUsage(w.App, w.TS, w.ModelRaw, w.SessionID, w.RecordID, w.Tokens)
	e.SourcePath = "dir/x.jsonl"
	w.EventKey = e.NativeSourceKey()
	w.Origins[0].Key = w.EventKey
	if _, err := db.WriteCollected(ctx, []EventWrite{w}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.ExecContext(ctx, `UPDATE usage_events SET session_id='a|b',model_raw='c',model_identity='c';
		UPDATE event_aliases SET identity_value='a|b|c|80|10|0|20'`); err != nil {
		t.Fatal(err)
	}
	initial := codexEvidenceCounts(t, ctx, db)
	for range 2 {
		s, err := db.WriteCollected(ctx, []EventWrite{w}, nil)
		if err != nil || s.UnprovenNative[model.Codex] != 1 || codexEvidenceCounts(t, ctx, db) != initial || len(codexBackups(t, db)) != 0 {
			t.Fatalf("missing prior proof should not authorize changes or backups: %+v / %v", s, err)
		}
	}
}
