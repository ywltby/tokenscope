package history

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
)

// Check the SQL actually sent by sqlc. Looking up one proxy must not walk all
// CCS origins or all Claude aliases for each message in a reimport.
type proxyPlanDB struct {
	sqlcgen.DBTX
	t *testing.T
}

func (p proxyPlanDB) check(ctx context.Context, query string, args ...any) {
	p.t.Helper()
	rows, err := p.DBTX.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		p.t.Fatal(err)
	}
	defer rows.Close()
	var details []string
	for rows.Next() {
		var detail string
		if err := rows.Scan(new(int), new(int), new(int), &detail); err != nil {
			p.t.Fatal(err)
		}
		if strings.Contains(detail, "(event_id=?") {
			return
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		p.t.Fatal(err)
	}
	p.t.Errorf("missing event lookup in %s: %v", strings.SplitN(query, "\n", 2)[0], details)
}

func (p proxyPlanDB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	p.check(ctx, query, args...)
	return p.DBTX.QueryContext(ctx, query, args...)
}

func (p proxyPlanDB) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	p.check(ctx, query, args...)
	return p.DBTX.QueryRowContext(ctx, query, args...)
}

func TestClaudeProxyLookupPlans(t *testing.T) {
	ctx := t.Context()
	db := openRollupTestHistory(t, ctx)
	q := sqlcgen.New(proxyPlanDB{db.reader, t})
	if _, err := q.ClaudeMessageProxy(ctx, "s|m"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	if _, err := q.FindClaudeProxyOrigin(ctx, 1); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	if _, err := q.ClaudeCCSReceipts(ctx, 1); err != nil {
		t.Fatal(err)
	}
	for _, list := range []func(context.Context, int64) ([]string, error){
		q.ListClaudeProxyMessages, q.ListEncodedClaudeMessages, q.ListClaudeCopyAliases,
	} {
		if _, err := list(ctx, 1); err != nil {
			t.Fatal(err)
		}
	}
}
