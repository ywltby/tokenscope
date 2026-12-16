package history

import (
	"database/sql"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
)

func TestZCodeEmptySessionRepairIsAtomic(t *testing.T) {
	for _, mode := range []string{"backup refusal", "registration failure"} {
		t.Run(mode, func(t *testing.T) {
			db, ctx := openFixtureHistory(t)
			e := model.UsageEvent{Agent: model.ZCode, Model: "m", RecordID: "request", SourcePath: "test/owner.db", Project: "C:/example", TS: time.Unix(100, 0)}
			scheme, value, _ := e.NativeIdentity()
			old := EventWrite{EventKey: e.NativeSourceKey(), App: e.Agent, TS: e.TS, ObservedAt: e.TS, SourceFile: e.SourcePath, ModelRaw: e.Model, ModelIdentity: e.Model, RecordID: &e.RecordID,
				ProjectKey: &e.Project, Tokens: model.TokenCounts{Input: 12, Output: 3}, Precedence: NativeLog,
				Origins: []EventOrigin{{Kind: "native_file", Key: e.NativeSourceKey(), App: e.Agent, ParserRevision: ParserRevision}},
				Aliases: []EventAlias{{App: e.Agent, Scheme: scheme, Value: value}}}
			file := SourceFileRecord{Key: SourceFileKey{App: e.Agent, Root: e.SourcePath, Path: e.SourcePath}, Fingerprint: "before", ContextRevision: "zcode-ledger-v2|history:1"}
			if _, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{old}, nil, []SourceFileRecord{file}); err != nil {
				t.Fatal(err)
			}
			// The legacy writer had no presence marker for a collapsed session.
			if err := sqlcgen.New(db.db).DeleteMeta(ctx, zcodeNullSessionKey(1)); err != nil {
				t.Fatal(err)
			}
			q := sqlcgen.New(db.reader)
			before, err := q.GetEvent(ctx, 1)
			if err != nil {
				t.Fatal(err)
			}
			counters := codexEvidenceCounts(t, ctx, db)
			next := old
			next.SessionID = &e.SessionID
			file.Fingerprint = "after"
			registrations := []SourceFileRecord{file}
			if mode == "backup refusal" {
				blockCorrectionBackup(t, db)
			} else {
				bad := file
				bad.Key.App = "invalid"
				registrations = append(registrations, bad)
			}
			_, err = db.WriteCollectedWithRegistrations(ctx, []EventWrite{next}, nil, registrations)
			if err == nil || mode == "backup refusal" && !strings.Contains(err.Error(), "同秒备份文件名已用尽") {
				t.Fatalf("expected blocked repair, got %v", err)
			}
			if after, err := q.GetEvent(ctx, 1); err != nil || !reflect.DeepEqual(before, after) || codexEvidenceCounts(t, ctx, db) != counters {
				t.Fatalf("partially changed row: %+v / %v", after, err)
			}
			if _, err := q.GetMeta(ctx, zcodeNullSessionKey(1)); !errors.Is(err, sql.ErrNoRows) {
				t.Errorf("unexpected NULL marker: %v", err)
			}
			if stored, err := db.SourceFile(ctx, file.Key); err != nil || stored.Fingerprint != "before" || stored.Observations != 1 {
				t.Fatalf("registration advanced %+v / %v", stored, err)
			}
			if mode == "backup refusal" {
				return
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			again, err := Open(ctx, db.Path())
			if err != nil {
				t.Fatal(err)
			}
			defer again.Close()
			snap, err := again.ReadSnapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer snap.Close()
			if _, err := snap.q.GetEvent(ctx, 1); err != nil {
				t.Fatal(err)
			}
			if out, err := again.WriteCollectedWithRegistrations(ctx, []EventWrite{next}, nil, []SourceFileRecord{file}); err != nil || out.Updated != 1 {
				t.Fatalf("retry %+v / %v", out, err)
			}
			frozen, err := snap.q.GetEvent(ctx, 1)
			if err != nil || !reflect.DeepEqual(before, frozen) {
				t.Fatalf("frozen query advanced: %+v / %v", frozen, err)
			}
			row, err := sqlcgen.New(again.reader).GetEvent(ctx, 1)
			if err != nil || row.SessionID == nil || *row.SessionID != "" || row.InputTokens != "12" || row.EventKey != before.EventKey {
				t.Fatalf("repaired row %+v / %v", row, err)
			}
		})
	}
}
