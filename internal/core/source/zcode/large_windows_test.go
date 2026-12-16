//go:build windows

package zcode

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestLargeDatabaseDoesNotBlockLedger(t *testing.T) {
	path := filepath.Join(testutil.RecycledTempDir(t), "large.sqlite")
	createFixture(t, path, `PRAGMA journal_mode=OFF;`+fixtureDDL(t)+`
		WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<420)
		INSERT INTO message SELECT printf('unrelated-%d',i),zeroblob(655360) FROM n;`)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() <= 256<<20 {
		t.Fatalf("fixture did not exceed the former database size limit: %d bytes", info.Size())
	}
	got, err := readFixture(t, path, MaxRoundEvents, MaxRoundBytes)
	if err != nil {
		t.Fatalf("unrelated conversation pages blocked ledger read: %v", err)
	}
	var total uint64
	for _, e := range got.Events {
		total += e.InputTokens + e.OutputTokens + e.CacheReadTokens + e.CacheWriteTokens
	}
	if len(got.Events) != 2 || got.Stats.LinesSeen != 5 || total != 1143 {
		t.Fatalf("unexpected ledger result: events=%d rows=%d total=%d", len(got.Events), got.Stats.LinesSeen, total)
	}
}
