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
