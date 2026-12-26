package history

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelid"
)

func TestRequestSettingsBackfillRejectsContradictoryCopies(t *testing.T) {
	fast := Row{SpeedTier: "Fast"}
	high := Row{ReasoningEffort: "high"}
	both := model.RequestSettings{SpeedTier: "Fast", ReasoningEffort: "high"}
	if !fast.canFillRequestSettings(both) || !high.canFillRequestSettings(both) {
		t.Fatal("a compatible replay should supply a missing setting")
	}
	if fast.canFillRequestSettings(model.RequestSettings{SpeedTier: "Standard", ReasoningEffort: "high"}) ||
		high.canFillRequestSettings(model.RequestSettings{SpeedTier: "Fast", ReasoningEffort: "low"}) ||
		fast.canFillRequestSettings(model.RequestSettings{}) {
		t.Fatal("incompatible or empty observations must leave settings alone")
	}
	// A replacement owns its explicit settings. It may inherit a missing
	// value only if the previous observation is compatible.
	row := Row{ModelRaw: "raw", OriginRank: int64(NativeLog), SpeedTier: "Fast", ReasoningEffort: "high"}
	w := EventWrite{App: model.ClaudeCode, Precedence: NativeLog, ModelRaw: "raw",
		RequestSettings: model.RequestSettings{SpeedTier: "Standard"}}
	d := withRequestSettings(row, storedWriteDecision{class: Update, payload: w})
	if d.settingsOnly || d.payload.RequestSettings != w.RequestSettings {
		t.Fatalf("combined conflicting observations: %+v", d)
	}
	w.RequestSettings.SpeedTier = "Fast"
	d = withRequestSettings(row, storedWriteDecision{class: Update, payload: w})
	if d.settingsOnly || d.payload.RequestSettings != both {
		t.Fatalf("lost compatible settings on replacement: %+v", d)
	}
}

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

func seedQuotaCorrection(t *testing.T, db *DB) (CodexQuotaPair, SourceFileRecord) {
	t.Helper()
	weak, strong := codexBackupPair("session", "resp", 4, 2)
	strong.Origins = strong.Origins[:1] // the v6 mirror ended at the quota row
	strong.Aliases[0].Value = "codex|1|session|resp"
	weak.TS = weak.TS.Add(time.Millisecond)
	weak.ObservedAt = weak.TS
	for _, w := range []*EventWrite{&weak, &strong} {
		e := model.UsageEvent{TS: w.TS, Agent: w.App, Model: w.ModelRaw, SessionID: *w.SessionID, Line: 4,
			SourcePath: "C:/synthetic/rollout.jsonl", InputTokens: w.Tokens.Input, OutputTokens: w.Tokens.Output}
		if w.RecordID != nil {
			e.RecordID = *w.RecordID
			e.Line = 2
		}
		w.EventKey = e.NativeSourceKey()
		w.Origins[0].Key = w.EventKey
	}
	file := SourceFileRecord{Key: SourceFileKey{App: model.Codex, Root: "c:/synthetic", Path: "c:/synthetic/rollout.jsonl"},
		Fingerprint: "123:45:" + strings.Repeat("a", 64), SizeBytes: 123, MTimeMS: 45, ContextRevision: "7|"}
	if _, err := db.WriteCollectedWithRegistrations(t.Context(), []EventWrite{strong, weak}, nil, []SourceFileRecord{file}); err != nil {
		t.Fatal(err)
	}
	file.ContextRevision = "7|codex-quota-v2"
	return CodexQuotaPair{Record: strong, Count: weak, File: file.Key}, file
}

func TestCodexQuotaCorrectionRequiresExactEvidence(t *testing.T) {
	for _, mode := range []string{"no-strong-origin", "other-response", "other-alias", "changed-file", "changed-content", "no-digest", "invalid-digest", "short-digest", "missing-file", "unresolved", "missing-checkpoint", "ccs-cost", "rekeyed-count"} {
		t.Run(mode, func(t *testing.T) {
			db, ctx := openFixtureHistory(t)
			pair, reg := seedQuotaCorrection(t, db)
			exec := func(sql string) {
				if _, err := db.db.ExecContext(ctx, sql); err != nil {
					t.Fatal(err)
				}
			}
			switch mode {
			case "no-strong-origin":
				exec("DELETE FROM event_origins WHERE event_id=1")
			case "other-response":
				exec("UPDATE usage_events SET record_id='other' WHERE id=1")
			case "other-alias":
				exec("INSERT INTO event_aliases(event_id,app,identity_scheme,identity_value) VALUES(2,'codex','external','another')")
			case "changed-file":
				reg.Fingerprint = "456:78:" + strings.Repeat("a", 64)
				reg.SizeBytes, reg.MTimeMS = 456, 78
			case "changed-content":
				reg.Fingerprint = "123:45:" + strings.Repeat("b", 64)
			case "no-digest", "invalid-digest", "short-digest":
				reg.Fingerprint = "123:45"
				if mode == "invalid-digest" {
					reg.Fingerprint += ":" + strings.Repeat("z", 64)
				}
				if mode == "short-digest" {
					reg.Fingerprint += ":" + strings.Repeat("a", 63)
				}
				// The old and new values agree, but neither proves the original bytes.
				exec("UPDATE source_files SET fingerprint='" + reg.Fingerprint + "'")
			case "missing-file":
				exec("UPDATE source_files SET state='missing'")
			case "unresolved":
				exec("UPDATE source_files SET diagnostic='codex_quota_ambiguous'")
			case "missing-checkpoint":
				exec("DELETE FROM source_files")
			case "ccs-cost":
				exec("UPDATE event_origins SET source_cost_usd='0.01' WHERE event_id=2")
			case "rekeyed-count":
				exec("UPDATE usage_events SET event_key='another' WHERE id=2")
			}
			before := codexEvidenceCounts(t, ctx, db)
			got, err := db.WriteCollectedWithRegistrations(ctx, nil, nil, []SourceFileRecord{reg}, pair)
			if err != nil || got.AmbiguousQuotaPairs != 1 || got.Deleted != 0 || len(codexBackups(t, db)) != 0 || codexEvidenceCounts(t, ctx, db) != before {
				t.Fatalf("insufficient proof accepted or hidden: %+v / %v", got, err)
			}
		})
	}
}

func TestCodexQuotaReplayedRecordCannotSupplyItsOwnMissingEvidence(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	pair, reg := seedQuotaCorrection(t, db)
	if _, err := db.db.ExecContext(ctx, "DELETE FROM event_origins WHERE event_id=1"); err != nil {
		t.Fatal(err)
	}
	for round := range 2 {
		got, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{pair.Record}, nil, []SourceFileRecord{reg}, pair)
		if err != nil || got.AmbiguousQuotaPairs != 1 || got.Deleted != 0 || len(codexBackups(t, db)) != 0 {
			t.Fatalf("round %d used fresh evidence for a historical deletion: %+v / %v", round, got, err)
		}
	}
}

func TestCodexQuotaMovesOnlyExplainedOriginsToTheirOwnResponses(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	pair, reg := seedQuotaCorrection(t, db)
	sibling := pair
	response := "second"
	sibling.Record.RecordID = &response
	sibling.Record.Aliases = []EventAlias{{App: model.Codex, Scheme: "codex-response", Value: "codex|1|session|second"}}
	for _, w := range []*EventWrite{&sibling.Record, &sibling.Count} {
		e := model.UsageEvent{TS: w.TS, Agent: w.App, Model: w.ModelRaw, SessionID: *w.SessionID, Line: 7,
			SourcePath: "C:/synthetic/rollout.jsonl", InputTokens: w.Tokens.Input, OutputTokens: w.Tokens.Output}
		if w.RecordID != nil {
			e.Line = 5
			e.RecordID = *w.RecordID
		}
		w.EventKey = e.NativeSourceKey()
		w.Origins = []EventOrigin{{Kind: "native_file", Key: w.EventKey, App: model.Codex, ParserRevision: ParserRevision}}
	}
	if _, err := db.WriteCollected(ctx, []EventWrite{sibling.Record, sibling.Count}, nil); err != nil {
		t.Fatal(err)
	}
	got, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{pair.Record, sibling.Record}, nil, []SourceFileRecord{reg}, pair, sibling)
	if err != nil || got.Deleted != 1 || got.AmbiguousQuotaPairs != 0 || len(codexBackups(t, db)) != 1 {
		t.Fatalf("repair %+v / %v", got, err)
	}
	q := sqlcgen.New(db.reader)
	for key, id := range map[string]int64{pair.Count.EventKey: 1, sibling.Count.EventKey: 3} {
		if owner, err := q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: "native_file", OriginKey: key}); err != nil || owner != id {
			t.Fatalf("count %q belongs to %d want %d / %v", key, owner, id, err)
		}
	}
}
