package history

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelid"
)

func TestCollectedCodexModelCorrectionKeepsFactIDOldProofAndReplay(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	q := sqlcgen.New(db.reader)
	old := codexModelWrite("old", "model-a")
	current := codexModelWrite("unrelated-v2", "model-c")
	if _, err := db.WriteCollected(ctx, []EventWrite{old, current}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.ExecContext(ctx, "UPDATE usage_events SET parser_revision=CASE event_key WHEN 'old' THEN 1 ELSE 2 END"); err != nil {
		t.Fatal(err)
	}
	oldID, err := q.FindEventByKey(ctx, old.EventKey)
	if err != nil {
		t.Fatal(err)
	}
	newWrite := codexModelWrite("new", "model-b")
	newWrite.ObservedAt = newWrite.ObservedAt.Add(time.Hour)
	out, err := db.WriteCollected(ctx, []EventWrite{newWrite}, nil)
	if err != nil || out.ModelsCorrected != 1 || out.Updated != 1 || out.Inserted != 0 || out.AliasesAdded != 1 || out.OriginsAdded != 0 {
		t.Fatalf("unique correction %+v / %v", out, err)
	}
	after, err := q.GetEvent(ctx, oldID)
	if err != nil || after.EventKey != old.EventKey || after.ModelRaw != newWrite.ModelRaw ||
		after.ModelIdentity != newWrite.ModelIdentity || after.ObservedAtSeconds != old.ObservedAt.Unix() || after.ParserRevision != ParserRevision {
		t.Fatalf("correction changed non-model fact %+v / %v", after, err)
	}
	for _, proof := range []EventAlias{old.Aliases[0], newWrite.Aliases[0]} {
		id, err := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: proof.App.String(), Scheme: proof.Scheme, Value: proof.Value})
		if err != nil || id != oldID {
			t.Fatalf("alias %v moved to %d / %v", proof, id, err)
		}
	}
	if _, err := q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: newWrite.Origins[0].Kind, OriginKey: newWrite.EventKey}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("model-only correction registered an unrelated source: %v", err)
	}
	out, err = db.WriteCollected(ctx, []EventWrite{old}, nil)
	if err != nil || out.Unchanged != 1 || out.ModelsCorrected != 0 {
		t.Fatalf("protected replay %+v / %v", out, err)
	}
	after, err = q.GetEvent(ctx, oldID)
	if err != nil || after.ModelRaw != newWrite.ModelRaw {
		t.Fatalf("replay undid correction %+v / %v", after, err)
	}
	gen, err := db.Generation(ctx)
	if err != nil || gen != 2 {
		t.Fatalf("replay changed generation: %d / %v", gen, err)
	}
	backups, err := filepath.Glob(db.path + ".correction-backup-*")
	if err != nil || len(backups) != 0 {
		t.Fatalf("model-only correction should not create a baseline-external backup: %v / %v", backups, err)
	}
}

func TestCollectedCodexModelCorrectionRefusesAmbiguityAndStrongRowsUseOriginalPath(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	a, b := codexModelWrite("a", "model-a"), codexModelWrite("b", "model-b")
	if _, err := db.WriteCollected(ctx, []EventWrite{a, b}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.ExecContext(ctx, "UPDATE usage_events SET parser_revision=1"); err != nil {
		t.Fatal(err)
	}
	c := codexModelWrite("c", "model-c")
	out, err := db.WriteCollected(ctx, []EventWrite{c}, nil)
	if err != nil || out.AmbiguousModels != 1 || out.Inserted != 0 || out.Updated != 0 {
		t.Fatalf("ambiguous case %+v / %v", out, err)
	}
	gen, err := db.Generation(ctx)
	if err != nil || gen != 1 {
		t.Fatalf("skipped ambiguity should not affect generation: %d / %v", gen, err)
	}
	strength := "strong-response"
	c.RecordID = &strength
	out, err = db.WriteCollected(ctx, []EventWrite{c}, nil)
	if err != nil || out.AmbiguousModels != 0 || out.Inserted != 1 {
		t.Fatalf("strong did not bypass weak candidate scan: %+v / %v", out, err)
	}
}

func TestCollectedCodexModelCorrectionOriginConflictRollsBackBeforeCurrentWrite(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	owner := codexModelWrite("other", "model-other")
	strength := "different-response"
	owner.RecordID = &strength
	old := codexModelWrite("old", "model-a")
	if _, err := db.WriteCollected(ctx, []EventWrite{old, owner}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.ExecContext(ctx, "UPDATE usage_events SET parser_revision=1 WHERE event_key='old'"); err != nil {
		t.Fatal(err)
	}
	first := codexModelWrite("would-insert", "model-d")
	first.TS = first.TS.Add(time.Second)
	correct := codexModelWrite("new", "model-b")
	correct.Origins = append(correct.Origins, owner.Origins[0])
	if _, err := db.WriteCollected(ctx, []EventWrite{first, correct}, nil); err == nil {
		t.Fatal("model correction took proof from a strong independent fact")
	}
	q := sqlcgen.New(db.reader)
	if _, err := q.FindEventByKey(ctx, first.EventKey); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("failed batch retained an earlier insertion: %v", err)
	}
	gen, err := db.Generation(ctx)
	if err != nil || gen != 1 {
		t.Fatalf("failed correction changed generation: %d / %v", gen, err)
	}
}

func codexModelWrite(id, raw string) EventWrite {
	at := time.Date(2026, 10, 22, 8, 0, 0, 123456789, time.UTC)
	session := "synthetic-collection-model"
	return EventWrite{
		EventKey: id, App: model.Codex, TS: at, ObservedAt: at, ModelRaw: raw,
		ModelIdentity: modelid.IdentityKey(raw), SessionID: &session, Precedence: NativeLog,
		Tokens:  model.TokenCounts{Input: 80, Output: 10, CacheRead: 20},
		Aliases: []EventAlias{{App: model.Codex, Scheme: "codex-usage", Value: session + "|" + raw + "|80|10|0|20"}},
		Origins: []EventOrigin{{Kind: "native_file", Key: id, App: model.Codex, ParserRevision: 1}},
	}
}
