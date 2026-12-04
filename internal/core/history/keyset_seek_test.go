package history

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/testutil"
)

type scanBindWitness struct {
	*sql.Tx
	name         string
	lower, upper int64
	calls        int
}

func (s *scanBindWitness) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if !strings.HasPrefix(query, "-- name: "+s.name+" :many\n") || len(args) != 7 {
		return nil, fmt.Errorf("unexpected SQL statement for %s", s.name)
	}
	windowStart, windowEnd, afterSecond := args[1].(int64), args[2].(int64), args[3].(int64)
	s.calls++
	if windowStart != max(s.lower, afterSecond) || windowEnd != s.upper {
		return nil, fmt.Errorf("%s batch %d bound [%d,%d] with after=%d, want [%d,%d]", s.name, s.calls, windowStart, windowEnd, afterSecond, max(s.lower, afterSecond), s.upper)
	}
	return s.Tx.QueryContext(ctx, query, args...)
}

func TestHistoryKeysetWindowStartFollowsCursorSecond(t *testing.T) {
	ctx := context.Background()
	h, err := Open(ctx, filepath.Join(testutil.RecycledTempDir(t), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	const seed = `WITH RECURSIVE seq(id) AS (
  SELECT 1 UNION ALL SELECT id+1 FROM seq WHERE id < 1536
)
INSERT INTO usage_events(id,event_key,app,ts_seconds,ts_nanos,model_raw,
  model_identity,identity_revision,input_tokens,output_tokens,cache_write_tokens,
  cache_read_tokens,observed_at_utc,observed_at_seconds,observed_at_nanos,parser_revision)
SELECT id,'keyset-synthetic:' || id,'claude-code',1770000000+id,500,'fixture',
  'fixture',1,'1','2','0','0','2026-02-02T00:00:00Z',1770000000,500,3 FROM seq;`
	if _, err = h.db.ExecContext(ctx, seed); err != nil {
		t.Fatal(err)
	}
	lower, upper := time.Unix(1770000001, 500), time.Unix(1770001536, 500)
	win := RowWindow{Start: &lower, End: &upper}
	for _, name := range []string{"ScanQueryRowIndex", "ScanEventsPage"} {
		t.Run(name, func(t *testing.T) {
			s, err := h.ReadSnapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			witness := &scanBindWitness{Tx: s.tx, name: name, lower: lower.Unix(), upper: upper.Unix()}
			s.q = sqlcgen.New(witness)
			var ids []int64
			switch name {
			case "ScanQueryRowIndex":
				err = s.StreamQueryRows(ctx, win, func(r QueryRow) error { ids = append(ids, r.ID); return nil })
			case "ScanEventsPage":
				err = s.ForEachRowBatchWindow(ctx, win, 256, func(rows []Row) error {
					for _, r := range rows {
						ids = append(ids, r.ID)
					}
					return nil
				})
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(ids) != 1535 || witness.calls != 6 {
				t.Fatalf("row count=%d physical batch count=%d", len(ids), witness.calls)
			}
			for i, id := range ids {
				if id != int64(i+1) {
					t.Fatalf("row %d is %d", i, id)
				}
			}
		})
	}
}
