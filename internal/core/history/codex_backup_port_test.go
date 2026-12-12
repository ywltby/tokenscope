package history

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3/driver"
	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
)

// Port of v0.11.0 correction_backup_policy.rs specifically distinguishing an
// ordinary replay from a weak mirror fact upgraded in the very same row.
func TestPortCodexWeakToStrongCorrectionRequiresSingleRecoverableBackup(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	weak, strong := codexBackupPair("session-synthetic", "resp-1", 0, 1)
	response := *strong.RecordID
	backups := func() []string {
		return codexBackups(t, db)
	}
	if out, err := db.WriteCollected(ctx, []EventWrite{weak}, nil); err != nil || out.Inserted != 1 || len(backups()) != 0 {
		t.Fatalf("original weak fact: %+v / %v", out, err)
	}
	writes, err := db.WriteCollected(ctx, []EventWrite{strong}, nil)
	if err != nil || writes.Updated != 1 || writes.Inserted != 0 {
		t.Fatalf("one in-place upgrade, not a new fact: %+v / %v", writes, err)
	}
	q := sqlcgen.New(db.reader)
	now, err := q.GetEvent(ctx, 1)
	if err != nil || now.EventKey != strong.EventKey || now.RecordID == nil || *now.RecordID != response {
		t.Fatalf("the original id must now hold the strong fact: %+v / %v", now, err)
	}
	paths := backups()
	if len(paths) != 1 {
		t.Fatalf("weak row id=%d changed from %q to %q, but got %d pre-correction backups, want 1",
			now.ID, weak.EventKey, now.EventKey, len(paths))
	}
	u := url.URL{Path: filepath.ToSlash(paths[0])}
	backup, err := driver.Open("file:" + u.EscapedPath() + "?mode=ro&immutable=1")
	if err != nil {
		t.Fatal(err)
	}
	defer backup.Close()
	before, err := sqlcgen.New(backup).GetEvent(ctx, 1)
	if err != nil || before.EventKey != weak.EventKey || before.RecordID != nil || before.InputTokens != "100" {
		t.Fatalf("backup must contain exact pre-correction fact: %+v / %v", before, err)
	}
	for range 3 {
		replay, err := db.WriteCollected(ctx, []EventWrite{strong}, nil)
		if err != nil || replay.Unchanged != 1 || len(backups()) != 1 {
			t.Fatalf("strong replay must not create another backup: %+v / %v", replay, err)
		}
	}
	generation, err := db.Generation(ctx)
	if err != nil || generation != 2 {
		t.Fatalf("strong replay changed history generation: %d / %v", generation, err)
	}
}

func TestPortCodexNormalStrongReplaysAndNewRecordsDoNotBackUp(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	_, a := codexBackupPair("thread-a", "response-a", 0, 1)
	_, b := codexBackupPair("thread-b", "response-b", 2, 3)
	for _, w := range []EventWrite{a, b} {
		w.Origins = w.Origins[:1]
		out, err := db.WriteCollected(ctx, []EventWrite{w}, nil)
		if err != nil || out.Inserted != 1 || len(codexBackups(t, db)) != 0 {
			t.Fatalf("new strong observation generated an unnecessary backup: %+v / %v", out, err)
		}
		for range 3 {
			out, err = db.WriteCollected(ctx, []EventWrite{w}, nil)
			if err != nil || out.Unchanged != 1 || len(codexBackups(t, db)) != 0 {
				t.Fatalf("strong replay generated an unnecessary backup: %+v / %v", out, err)
			}
		}
	}
	if gen, err := db.Generation(ctx); err != nil || gen != 2 {
		t.Fatalf("replay changed generation: %v / %v", gen, err)
	}
}

func TestPortCodexBatchBacksUpTwoUpgradesOnceAndAuthorizesDependentWeakTakeover(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	weakA, strongA := codexBackupPair("thread-a", "response-a", 0, 4)
	weakB, strongB := codexBackupPair("thread-b", "response-b", 1, 5)
	weakTakeover, _ := codexBackupPair("thread-a", "unrelated", 2, 6)
	if _, err := db.WriteCollected(ctx, []EventWrite{weakA, weakB}, nil); err != nil {
		t.Fatal(err)
	}
	out, err := db.WriteCollected(ctx, []EventWrite{strongA, strongB, weakTakeover}, nil)
	if err != nil || out.Updated != 2 || out.Inserted != 1 || len(codexBackups(t, db)) != 1 {
		t.Fatalf("two upgrades and dependent weak takeover require one backup: %+v / %v, backups=%v", out, err, codexBackups(t, db))
	}
	q := sqlcgen.New(db.reader)
	for i, want := range []EventWrite{strongA, strongB, weakTakeover} {
		row, err := q.GetEvent(ctx, int64(i+1))
		if err != nil || row.EventKey != want.EventKey || !sameText(row.RecordID, want.RecordID) || row.InputTokens != "100" ||
			row.OutputTokens != "10" {
			t.Fatalf("row %d saved incorrect identity or totals: %+v / %v", i+1, row, err)
		}
	}
	a := weakTakeover.Aliases[0]
	aliasOwner, err := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: a.App.String(), Scheme: a.Scheme, Value: a.Value})
	if err != nil || aliasOwner != 3 {
		t.Fatalf("weak alias was not moved to newly isolated weak fact: %v / %v", aliasOwner, err)
	}
	u := url.URL{Path: filepath.ToSlash(codexBackups(t, db)[0])}
	bak, err := driver.Open("file:" + u.EscapedPath() + "?mode=ro&immutable=1")
	if err != nil {
		t.Fatal(err)
	}
	defer bak.Close()
	old := sqlcgen.New(bak)
	for i, want := range []EventWrite{weakA, weakB} {
		row, err := old.GetEvent(ctx, int64(i+1))
		if err != nil || row.EventKey != want.EventKey || row.RecordID != nil {
			t.Fatalf("one backup did not capture both old facts: %+v / %v", row, err)
		}
	}
	if _, err := old.GetEvent(ctx, 3); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("backup taken after a partial write: %v", err)
	}
}

func TestPortCodexBackupFailurePreservesEntireBatchFactsEvidenceAndGeneration(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	weak, strong := codexBackupPair("session-synthetic", "resp-1", 0, 1)
	unrelated, _ := codexBackupPair("other-session", "other-response", 2, 3)
	if _, err := db.WriteCollected(ctx, []EventWrite{weak}, nil); err != nil {
		t.Fatal(err)
	}
	q := sqlcgen.New(db.reader)
	before, err := q.GetEvent(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	initial := codexEvidenceCounts(t, ctx, db)
	blockCorrectionBackup(t, db)
	reg := SourceFileRecord{Key: SourceFileKey{App: model.Codex, Root: "synthetic/source", Path: "synthetic/source/next.jsonl"}, Fingerprint: "must-not-commit"}
	out, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{unrelated, strong}, nil, []SourceFileRecord{reg})
	if err == nil || !strings.Contains(err.Error(), "同秒备份文件名已用尽") {
		t.Fatalf("the correction batch should fail before any write when backup cannot be created: %+v / %v", out, err)
	}
	after, err := q.GetEvent(ctx, 1)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("existing fact changed despite refused backup: before=%+v after=%+v err=%v", before, after, err)
	}
	if final := codexEvidenceCounts(t, ctx, db); final != initial {
		t.Fatalf("facts, aliases, origins or generation changed despite refused backup: %v -> %v", initial, final)
	}
	if _, err := db.SourceFile(ctx, reg.Key); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("source fingerprint committed despite refused backup: %v", err)
	}
}

func TestClaudeWinnerRefusedBackupLeavesProofAndFactUntouched(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	a := claudeProofWrite("dir/a.jsonl", "C:/a", 2)
	z := claudeProofWrite("dir/z.jsonl", "C:/z", 7)
	if _, err := db.WriteCollected(ctx, []EventWrite{a}, nil); err != nil {
		t.Fatal(err)
	}
	initial := codexEvidenceCounts(t, ctx, db)
	q := sqlcgen.New(db.reader)
	before, err := q.GetEvent(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	key, metaErr := q.GetMeta(ctx, "claude_winner_key:1")
	blockCorrectionBackup(t, db)
	reg := SourceFileRecord{Key: SourceFileKey{App: z.App, Root: "dir", Path: "dir/z.jsonl"}, Fingerprint: "blocked"}
	if _, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{z}, nil, []SourceFileRecord{reg}); err == nil || !strings.Contains(err.Error(), "同秒备份文件名已用尽") {
		t.Fatalf("correction without a backup: %v", err)
	}
	if after, err := q.GetEvent(ctx, 1); err != nil || !reflect.DeepEqual(after, before) || codexEvidenceCounts(t, ctx, db) != initial {
		t.Errorf("changed facts or evidence: %+v / %v", after, err)
	}
	if value, err := q.GetMeta(ctx, "claude_winner_key:1"); err != metaErr || value != key {
		t.Errorf("changed winner %q / %v", value, err)
	}
	if _, err := db.SourceFile(ctx, reg.Key); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("registered checkpoint %v", err)
	}
}

func blockCorrectionBackup(t *testing.T, db *DB) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	for offset := -1; offset < 10; offset++ {
		stamp := now.Add(time.Duration(offset) * time.Second).Format("20060102T150405Z")
		for suffix := range 100 {
			path := db.path + ".correction-backup-" + stamp
			if suffix != 0 {
				path += "-" + strconv.Itoa(suffix)
			}
			if err := os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestQuotaCorrectionBackupFailurePreservesBothFacts(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	pair, reg := seedQuotaCorrection(t, db)
	before := codexEvidenceCounts(t, ctx, db)
	blockCorrectionBackup(t, db)
	_, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{pair.Record}, nil, []SourceFileRecord{reg}, pair)
	if err == nil || !strings.Contains(err.Error(), "同秒备份文件名已用尽") {
		t.Fatalf("expected backup refusal, got %v", err)
	}
	if got := codexEvidenceCounts(t, ctx, db); got != before {
		t.Fatalf("changed durable evidence: %v -> %v", before, got)
	}
	if old, err := db.SourceFile(ctx, reg.Key); err != nil || old.ContextRevision != "7|" || old.Observations != 1 {
		t.Fatalf("advanced checkpoint %+v / %v", old, err)
	}
}

func TestPortCodexBackupDoesNotAuthorizeUnplannedCorrectionElsewhereInBatch(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	weak, strong := codexBackupPair("thread", "resp-1", 0, 1)
	if _, err := db.WriteCollected(ctx, []EventWrite{weak}, nil); err != nil {
		t.Fatal(err)
	}
	// At preflight neither Claude row exists. An authorized Codex upgrade
	// must not make this unrelated, newly created bridge eligible to merge.
	a := EventWrite{EventKey: "unplanned-a", App: model.ClaudeCode, TS: weak.TS, ObservedAt: weak.TS,
		ModelRaw: "fixture", ModelIdentity: "fixture", Precedence: NativeLog, Tokens: weak.Tokens}
	b := a
	b.EventKey = "unplanned-b"
	b.Aliases = []EventAlias{{App: a.App, Scheme: "claude-copy", Value: "synthetic-bridge"}}
	bridge := a
	bridge.Aliases = b.Aliases
	_, err := db.WriteCollected(ctx, []EventWrite{strong, a, b, bridge}, nil)
	if !errors.Is(err, errNeedsCorrectionBackup) {
		t.Fatalf("unplanned correction gained authority from an earlier write: %v", err)
	}
	if counts := codexEvidenceCounts(t, ctx, db); counts != [4]uint64{1, 1, 1, 1} {
		t.Fatalf("rejected batch made partial fact/proof changes: %v", counts)
	}
	if paths := codexBackups(t, db); len(paths) != 1 {
		t.Fatalf("only the legitimate preplanned upgrade required a backup: %v", paths)
	}
}

func TestPortCodexSingleBatchMayUpgradeItsOwnUncommittedWeakObservation(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	weak, strong := codexBackupPair("thread", "resp-1", 0, 1)
	out, err := db.WriteCollected(ctx, []EventWrite{weak, strong}, nil)
	if err != nil || out.Inserted != 1 || out.Updated != 1 || len(codexBackups(t, db)) != 0 {
		t.Fatalf("fresh same-transaction identity became a persisted-fact correction: %+v / %v", out, err)
	}
	row, err := sqlcgen.New(db.reader).GetEvent(ctx, 1)
	if err != nil || !sameText(row.RecordID, strong.RecordID) || row.EventKey != strong.EventKey {
		t.Fatalf("atomic new fact did not adopt its generated strong identity: %+v / %v", row, err)
	}
}

func TestPortCodexWeakTakeoverOfPreviouslyUpgradedFactMakesSecondRecoverableBackup(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	weak, strong := codexBackupPair("synthetic", "response", 0, 1)
	takeover, _ := codexBackupPair("synthetic", "ignored", 2, 3)
	for i, entry := range []EventWrite{weak, strong, takeover} {
		out, err := db.WriteCollected(ctx, []EventWrite{entry}, nil)
		if err != nil || len(codexBackups(t, db)) != i ||
			(i == 1 && out.Updated != 1) || (i != 1 && out.Inserted != 1) {
			t.Fatalf("round %d incorrect write or separate backup count: %+v / %v / %v", i, out, err, codexBackups(t, db))
		}
	}
	q := sqlcgen.New(db.reader)
	for i, expected := range []EventWrite{strong, takeover} {
		row, err := q.GetEvent(ctx, int64(i+1))
		if err != nil || row.EventKey != expected.EventKey || !sameText(row.RecordID, expected.RecordID) ||
			row.InputTokens != "100" || row.OutputTokens != "10" {
			t.Fatalf("unrelated strong/weak facts did not keep their whole token buckets: %+v / %v", row, err)
		}
	}
	a := weak.Aliases[0]
	id, err := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: a.App.String(), Scheme: a.Scheme, Value: a.Value})
	if err != nil || id != 2 {
		t.Fatalf("weak alias did not move onto new independent weak observation: id=%d / %v", id, err)
	}
	kinds := map[string]bool{}
	for _, bp := range codexBackups(t, db) {
		u := url.URL{Path: filepath.ToSlash(bp)}
		bak, err := driver.Open("file:" + u.EscapedPath() + "?mode=ro&immutable=1")
		if err != nil {
			t.Fatal(err)
		}
		past := sqlcgen.New(bak)
		first, err := past.GetEvent(ctx, 1)
		_, secondErr := past.GetEvent(ctx, 2)
		closeErr := bak.Close()
		if err != nil || closeErr != nil || !errors.Is(secondErr, sql.ErrNoRows) {
			t.Fatalf("backup does not preserve state before its correction: %+v / %v / %v / %v", first, err, secondErr, closeErr)
		}
		kinds[first.EventKey] = true
	}
	if !kinds[weak.EventKey] || !kinds[strong.EventKey] {
		t.Fatalf("missing preimages before both durable scopes: %v", kinds)
	}
}

func codexEvidenceCounts(t *testing.T, ctx context.Context, db *DB) [4]uint64 {
	t.Helper()
	var count [4]uint64
	for i, name := range []string{"usage_events", "event_aliases", "event_origins"} {
		if err := db.reader.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+name).Scan(&count[i]); err != nil {
			t.Fatal(err)
		}
	}
	gen, err := db.Generation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	count[3] = gen
	return count
}

func codexBackups(t *testing.T, db *DB) []string {
	t.Helper()
	list, err := filepath.Glob(db.path + ".correction-backup-*")
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func codexBackupPair(session, response string, weakPosition, strongPosition int) (weak, strong EventWrite) {
	at := time.Date(2026, 10, 15, 8, 0, 0, 0, time.UTC)
	project := "C:/synthetic/project"
	key := func(line int, suffix string) string {
		return "native|codex|C:/synthetic/rollout.jsonl|" + strconv.Itoa(line) + "|" + suffix
	}
	origin := func(key string) EventOrigin {
		return EventOrigin{Kind: "native_file", Key: key, App: model.Codex, ParserRevision: ParserRevision}
	}
	weak = EventWrite{
		EventKey: key(weakPosition, "weak-"+strconv.Itoa(weakPosition)),
		TS:       at, ObservedAt: at, App: model.Codex, ModelRaw: "gpt-5.4", ModelIdentity: "gpt54",
		SessionID: &session, ProjectKey: &project, SessionInitialCWD: &project, EventCWD: &project,
		Precedence: NativeLog, Tokens: model.TokenCounts{Input: 100, Output: 10},
		Aliases: []EventAlias{{App: model.Codex, Scheme: "codex-usage", Value: session + "|gpt-5.4|100|10|0|0"}},
	}
	weak.Origins = []EventOrigin{origin(weak.EventKey)}
	strong = weak
	strong.EventKey = key(strongPosition, "strong-"+response)
	strong.RecordID = &response
	strong.Origins = []EventOrigin{origin(strong.EventKey), origin(weak.EventKey)}
	strong.Aliases = []EventAlias{{App: model.Codex, Scheme: "codex-response", Value: "thread-synthetic|" + response}}
	return weak, strong
}
