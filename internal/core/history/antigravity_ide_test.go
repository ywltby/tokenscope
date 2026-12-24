package history

import (
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelid"
)

func ideTestGroup(cascade, response string, detailed bool) model.AntigravityIDEGroup {
	return model.AntigravityIDEGroup{CascadeID: cascade, TrajectoryID: "t", Kind: "MAIN", Index: 0, Detailed: detailed, ResponseIDs: []string{response}}
}

func ideTestFile(cascade, path, fingerprint string, groups ...model.AntigravityIDEGroup) SourceFileRecord {
	return SourceFileRecord{
		Key:         SourceFileKey{App: model.AntigravityIDE, Root: "c:/synthetic/root", Path: path},
		Fingerprint: fingerprint, ContextRevision: "7|ide-test", AntigravityIDEGroups: groups,
	}
}

func ideTestWrite(path, session, response string, at time.Time, input uint64) EventWrite {
	event := model.UsageEvent{
		TS: at, Agent: model.AntigravityIDE, Model: model.UnknownModel, ModelMissing: true,
		SessionID: session, RecordID: response, Project: model.UnknownProject, SourcePath: path,
		InputTokens: input,
	}
	scheme, value, _ := event.NativeIdentity()
	identity := modelid.IdentityKey(event.Model)
	return EventWrite{
		EventKey: event.NativeSourceKey(), App: model.AntigravityIDE, TS: at, ObservedAt: at,
		ModelRaw: event.Model, ModelIdentity: identity, ModelMissing: true,
		SessionID: &session, RecordID: &response, Tokens: event.TokenCounts(), Precedence: NativeLog,
		Aliases: []EventAlias{{App: model.AntigravityIDE, Scheme: scheme, Value: value}},
		Origins: []EventOrigin{{App: model.AntigravityIDE, Kind: "native_file", Key: event.NativeSourceKey()}},
	}
}

func ideCounts(t *testing.T, db *DB) (groups, responses, events int) {
	t.Helper()
	for _, target := range []struct {
		query string
		out   *int
	}{
		{"SELECT COUNT(*) FROM antigravity_ide_groups", &groups},
		{"SELECT COUNT(*) FROM antigravity_ide_group_responses", &responses},
		{"SELECT COUNT(*) FROM usage_events WHERE app='antigravity-ide'", &events},
	} {
		if err := db.reader.QueryRow(target.query).Scan(target.out); err != nil {
			t.Fatal(err)
		}
	}
	return groups, responses, events
}

func TestAntigravityIDEGroupEvidenceRequiresProvableGrowth(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	base := time.Date(2026, 12, 24, 1, 2, 3, 0, time.UTC)
	path := "c:/synthetic/root/conversations/a.pb"
	file := ideTestFile("cascade", path, "fp1", ideTestGroup("cascade", "a", true))
	inserted, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{ideTestWrite(path, "cascade", "a", base, 10)}, nil, []SourceFileRecord{file})
	if err != nil || inserted.Inserted != 1 {
		t.Fatalf("first IDE write=%+v err=%v", inserted, err)
	}
	if groups, responses, events := ideCounts(t, db); groups != 1 || responses != 1 || events != 1 {
		t.Fatalf("first evidence groups=%d responses=%d events=%d", groups, responses, events)
	}
	gen, err := db.Generation(ctx)
	if err != nil || gen != 1 {
		t.Fatalf("generation after first IDE write=%d err=%v", gen, err)
	}

	growth := ideTestFile("cascade", path, "fp2", model.AntigravityIDEGroup{
		CascadeID: "cascade", TrajectoryID: "t", Kind: "MAIN", Index: 0, Detailed: true, ResponseIDs: []string{"a", "b"},
	})
	if summary, err := db.WriteCollectedWithRegistrations(ctx, nil, nil, []SourceFileRecord{growth}); err != nil || summary.Deleted != 0 {
		t.Fatalf("provable detail growth=%+v err=%v", summary, err)
	}
	if groups, responses, events := ideCounts(t, db); groups != 1 || responses != 2 || events != 1 {
		t.Fatalf("grown evidence groups=%d responses=%d events=%d", groups, responses, events)
	}
	if gen, err := db.Generation(ctx); err != nil || gen != 2 {
		t.Fatalf("generation after detail growth=%d err=%v", gen, err)
	}
	stored, err := db.SourceFile(ctx, file.Key)
	if err != nil || stored.Fingerprint != "fp2" {
		t.Fatalf("source fingerprint after growth=%+v err=%v", stored, err)
	}

	shrink := ideTestFile("cascade", path, "fp3", ideTestGroup("cascade", "a", true))
	if _, err := db.WriteCollectedWithRegistrations(ctx, nil, nil, []SourceFileRecord{shrink}); err == nil {
		t.Fatal("detail removal accepted")
	}
	if groups, responses, events := ideCounts(t, db); groups != 1 || responses != 2 || events != 1 {
		t.Fatalf("rejected detail removal changed evidence groups=%d responses=%d events=%d", groups, responses, events)
	}
	if stored, err := db.SourceFile(ctx, file.Key); err != nil || stored.Fingerprint != "fp2" {
		t.Fatalf("rejected growth advanced fingerprint=%+v err=%v", stored, err)
	}

	switched := ideTestFile("cascade", path, "fp3", ideTestGroup("cascade", "a", false))
	if _, err := db.WriteCollectedWithRegistrations(ctx, nil, nil, []SourceFileRecord{switched}); err == nil {
		t.Fatal("summary/detail layer switch accepted")
	}
	if stored, err := db.SourceFile(ctx, file.Key); err != nil || stored.Fingerprint != "fp2" {
		t.Fatalf("rejected layer switch advanced fingerprint=%+v err=%v", stored, err)
	}
}

func TestAntigravityIDEBackfillsOnlyMissingModel(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	at := time.Date(2026, 1, 18, 1, 2, 3, 4, time.UTC)
	old := ideTestWrite("a.pb", "original", "response", at, 10)
	project := "D:/original"
	old.ProjectKey = &project
	if _, err := db.WriteCollected(ctx, []EventWrite{old}, nil); err != nil {
		t.Fatal(err)
	}
	q := sqlcgen.New(db.reader)
	id, err := q.FindEventByKey(ctx, old.EventKey)
	if err != nil {
		t.Fatal(err)
	}
	e := model.UsageEvent{Agent: model.AntigravityIDE, RecordID: "response", SessionID: "copy",
		TS: at, InputTokens: 10, Model: "gemini-3-pro-high", SourcePath: "b.pb"}
	key := SourceFileKey{App: e.Agent, Path: e.SourcePath}
	check := func(event model.UsageEvent, conflict bool) {
		t.Helper()
		got, err := db.CheckAntigravityIDECandidates(ctx, []AntigravityIDECandidate{{File: key, Events: []model.UsageEvent{event}}})
		if err != nil || got[key] != conflict {
			t.Fatalf("preflight conflict=%v want=%v err=%v", got[key], conflict, err)
		}
	}
	changed := e
	changed.InputTokens++
	check(changed, true)
	changed = e
	changed.TS = at.Add(time.Nanosecond)
	check(changed, true)
	check(e, false)
	w := ideTestWrite(e.SourcePath, e.SessionID, e.RecordID, at, e.InputTokens)
	w.ModelRaw, w.ModelIdentity, w.ModelMissing = e.Model, modelid.IdentityKey(e.Model), false
	out, err := db.WriteCollected(ctx, []EventWrite{w}, nil)
	if err != nil || out.Updated != 1 || out.Inserted != 0 {
		t.Fatalf("backfill %+v err=%v", out, err)
	}
	if out, err := db.WriteCollected(ctx, []EventWrite{w}, nil); err != nil || out.Unchanged != 1 {
		t.Fatalf("replay %+v err=%v", out, err)
	}
	e.Model = "claude-opus-4-5-thinking"
	check(e, true)
	w.ModelRaw, w.ModelIdentity = e.Model, modelid.IdentityKey(e.Model)
	if _, err := db.WriteCollected(ctx, []EventWrite{w}, nil); err == nil {
		t.Fatal("replaced a known model")
	}
	row, err := q.GetEvent(ctx, id)
	if err != nil || row.ModelRaw != "gemini-3-pro-high" || row.ModelIdentity != modelid.IdentityKey(row.ModelRaw) ||
		row.ModelMissing != 0 || row.InputTokens != "10" || row.EventKey != old.EventKey ||
		!sameText(row.SessionID, old.SessionID) || !sameText(row.ProjectKey, old.ProjectKey) {
		t.Fatalf("stored row=%+v err=%v", row, err)
	}
	if gen, err := db.Generation(ctx); err != nil || gen != 2 {
		t.Fatalf("generation=%d err=%v", gen, err)
	}
}

func TestAntigravityIDEResponseConflictAbortsSession(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	base := time.Date(2026, 12, 24, 1, 2, 3, 0, time.UTC)
	path := "c:/synthetic/root/conversations/a.pb"
	file := ideTestFile("cascade", path, "fp1", ideTestGroup("cascade", "a", true))
	if _, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{ideTestWrite(path, "cascade", "a", base, 10)}, nil, []SourceFileRecord{file}); err != nil {
		t.Fatal(err)
	}
	conflictFile := ideTestFile("cascade", path, "fp2", ideTestGroup("cascade", "a", true))
	if _, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{ideTestWrite(path, "cascade", "a", base, 20)}, nil, []SourceFileRecord{conflictFile}); err == nil {
		t.Fatal("same response ID with different buckets was accepted")
	}
	if groups, responses, events := ideCounts(t, db); groups != 1 || responses != 1 || events != 1 {
		t.Fatalf("conflict evidence groups=%d responses=%d events=%d", groups, responses, events)
	}
	var input string
	if err := db.reader.QueryRow("SELECT input_tokens FROM usage_events WHERE app='antigravity-ide'").Scan(&input); err != nil || input != "10" {
		t.Fatalf("accepted IDE usage overwritten: %q err=%v", input, err)
	}
	if stored, err := db.SourceFile(ctx, file.Key); err != nil || stored.Fingerprint != "fp1" {
		t.Fatalf("conflicting session advanced fingerprint=%+v err=%v", stored, err)
	}
	if gen, err := db.Generation(ctx); err != nil || gen != 1 {
		t.Fatalf("conflicting session advanced generation=%d err=%v", gen, err)
	}
}

func TestAntigravityIDECandidatesRejectAmbiguousSessionsAndStoredConflicts(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	base := time.Date(2026, 12, 24, 1, 2, 3, 0, time.UTC)
	event := func(session, response string, input uint64) model.UsageEvent {
		return model.UsageEvent{
			TS: base, Agent: model.AntigravityIDE, Model: model.UnknownModel, ModelMissing: true,
			SessionID: session, RecordID: response, Project: model.UnknownProject,
			SourcePath: "c:/synthetic/root/conversations/x.pb", InputTokens: input,
		}
	}
	fileA := SourceFileKey{App: model.AntigravityIDE, Root: "c:/synthetic/root", Path: "c:/synthetic/root/conversations/a.pb"}
	fileB := SourceFileKey{App: model.AntigravityIDE, Root: "c:/synthetic/root", Path: "c:/synthetic/root/conversations/b.pb"}
	fileC := SourceFileKey{App: model.AntigravityIDE, Root: "c:/synthetic/root", Path: "c:/synthetic/root/conversations/c.pb"}
	group := func(response string, detailed bool, index int) []model.AntigravityIDEGroup {
		return []model.AntigravityIDEGroup{{CascadeID: "cascade", TrajectoryID: "t", Kind: "MAIN", Index: index, Detailed: detailed, ResponseIDs: []string{response}}}
	}
	candidates := []AntigravityIDECandidate{
		{File: fileA, Groups: group("a", false, 0), Events: []model.UsageEvent{event("cascade", "a", 10)}},
		{File: fileB, Groups: []model.AntigravityIDEGroup{{CascadeID: "cascade", TrajectoryID: "t", Kind: "MAIN", Index: 0, Detailed: true, ResponseIDs: []string{"a", "b"}}}, Events: []model.UsageEvent{event("cascade", "a", 10), event("cascade", "b", 5)}},
		{File: fileC, Groups: group("c", true, 1), Events: []model.UsageEvent{event("cascade", "c", 7)}},
	}
	// Two files of the same round cannot share a group with different
	// selected layers; the third valid file must remain unambiguous.
	conflicts, err := db.CheckAntigravityIDECandidates(ctx, candidates)
	if err != nil {
		t.Fatal(err)
	}
	if !conflicts[fileA] || !conflicts[fileB] || conflicts[fileC] {
		t.Fatalf("group ambiguity conflicts=%v", conflicts)
	}

	// A surviving session whose response ID was stored with other buckets
	// must conflict as a whole. Seed it with matching group evidence first.
	valid := candidates[2]
	valid.Groups = group("c", true, 1)
	valid.Events = []model.UsageEvent{event("cascade", "c", 7)}
	write := ideTestWrite(valid.File.Path, "cascade", "c", base, 7)
	if _, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{write}, nil, []SourceFileRecord{{Key: valid.File, Fingerprint: "fp1", AntigravityIDEGroups: valid.Groups}}); err != nil {
		t.Fatal(err)
	}
	changed := valid
	changed.Events = []model.UsageEvent{event("cascade", "c", 8)}
	conflicts, err = db.CheckAntigravityIDECandidates(ctx, []AntigravityIDECandidate{changed})
	if err != nil || !conflicts[fileC] {
		t.Fatalf("stored fact conflict=%v err=%v", conflicts, err)
	}
}
