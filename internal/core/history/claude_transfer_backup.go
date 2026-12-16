package history

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/ncruces/go-sqlite3"
	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
)

// A pre-digest transfer can already have polluted a history. The released
// proxy is now raw, the other proxy holds its terminal. Never copy data out
// of a backup: only test the exact before-image proposed by the complete
// CCS snapshot and the current history. No scan runs during collection.
type priorProxyTransfer struct {
	backup     string
	generation int64
	sender     Row
	receiver   *ClaudeProxyClaims
	donor      EventWrite
}

func (w *EventWrite) successfulProxy() bool {
	return len(w.Origins) == 1 && w.Origins[0].CCSSuccessfulProxy && w.Origins[0].Kind == "ccs_request" && w.Origins[0].Key == w.EventKey
}

// The source batch must prove zero. Neither a lower reading in a newer
// file nor an absent cache field on a donor is sufficient by itself.
func (s *ReadSnapshot) releasedProxyCache(ctx context.Context, row Row, w EventWrite, writes []EventWrite) (*priorProxyTransfer, error) {
	if row.ID <= 0 || row.CacheWriteTokens == "0" || w.Tokens.CacheWrite != 0 || w.PreviousProxy != nil || w.ProxySplit != nil ||
		nonempty(w.RecordID) || !strings.HasPrefix(w.EventKey, "ccs|claude|proxy|") {
		return nil, nil
	}
	row.CacheWriteTokens = "0"
	if !row.MatchesCCSSource(w) {
		return nil, nil
	}
	// Reject ordinary later or smaller readings before inspecting any
	// donor. In particular a legitimately nonzero initial batch stops here.
	if ok, err := proxyBatchProvesZero(ctx, s.q, row); err != nil || !ok {
		return nil, err
	}
	for i := range writes {
		to := &writes[i]
		if !to.successfulProxy() || to.EventKey == w.EventKey || to.PreviousProxy != nil || to.ProxySplit != nil ||
			len(to.Aliases) != 1 || !validCCSSession(to.CCSSession, to.Aliases[0]) {
			continue
		}
		donor := *to.CCSSession
		if ok, err := legacyProxyMatches(row, donor); err != nil {
			return nil, err
		} else if !ok {
			continue
		}
		p, err := s.previousTransfer(ctx, w, *to, donor, false)
		if err != nil || p != nil {
			return p, err
		}
	}
	return nil, nil
}

func (s *ReadSnapshot) previousTransfer(ctx context.Context, from, to, donor EventWrite, collision bool) (*priorProxyTransfer, error) {
	p, err := readTransfer(ctx, s.q, from, to, donor, collision)
	if p == nil || err != nil || s.path == "" {
		return nil, err
	}
	rows, err := p.previousRows(ctx, s.q)
	if err != nil || rows == nil {
		return nil, err
	}
	prefix := correctionPrefix(s.path)
	entries, err := os.ReadDir(filepath.Dir(prefix))
	if err != nil {
		return nil, ctx.Err()
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		suffix, ok := strings.CutPrefix(entry.Name(), filepath.Base(prefix))
		if !ok || !entry.Type().IsRegular() {
			continue
		}
		stamp, n, numbered := strings.Cut(suffix, "-")
		if _, err := time.Parse(correctionStamp, stamp); err != nil {
			continue
		}
		if numbered {
			i, err := strconv.Atoi(n)
			if err != nil || i < 1 || i >= 100 || strconv.Itoa(i) != n {
				continue
			}
		}
		p.backup = prefix + suffix
		if ok, err := p.confirm(ctx, rows); err != nil {
			return nil, err
		} else if ok {
			return p, nil
		}
	}
	return nil, ctx.Err()
}

func readTransfer(ctx context.Context, q *sqlcgen.Queries, from, to, donor EventWrite, collision bool) (*priorProxyTransfer, error) {
	if !from.successfulProxy() || !to.successfulProxy() || from.EventKey == to.EventKey || !sameText(from.SessionID, donor.SessionID) || len(donor.Aliases) != 1 ||
		!validCCSSession(&donor, donor.Aliases[0]) || nonempty(from.RecordID) || nonempty(to.RecordID) {
		return nil, nil
	}
	id, err := q.FindEventByKey(ctx, from.EventKey)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	curr, err := q.GetEvent(ctx, id)
	if err != nil {
		return nil, err
	}
	raw := Row(curr)
	if !collision {
		if raw.CacheWriteTokens == "0" || from.Tokens.CacheWrite != 0 || donor.Tokens.CacheWrite != 0 {
			return nil, nil
		}
		raw.CacheWriteTokens = "0"
	}
	if !raw.MatchesCCSSource(from) {
		return nil, nil
	}
	if ok, err := legacyProxyHit(ctx, q, raw, donor); err != nil || !ok {
		return nil, err
	}
	if err := verifyStandaloneProxy(ctx, q, raw); err != nil {
		return nil, err
	}
	aliases, err := q.ListClaudeProxyMessages(ctx, id)
	if err != nil || len(aliases) > 1 || len(aliases) == 1 && (len(from.Aliases) != 1 || from.Aliases[0].Value != aliases[0]) {
		return nil, err
	}
	if collision {
		if len(aliases) != 0 || nonempty(to.SessionID) {
			return nil, nil
		}
	} else if ok, err := proxyBatchProvesZero(ctx, q, raw); err != nil || !ok {
		return nil, err
	}
	c, err := readProxyClaims(ctx, q, to, []string{donor.Aliases[0].Value}, []EventWrite{donor})
	if err != nil || c == nil || c.native == nil || c.winner == "" || !c.initialRead || c.legacy != nil || c.reanchor || len(c.sessionKeys) != 0 {
		return nil, err
	}
	if _, err := q.GetMeta(ctx, proxyProofKey(c.id)); !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return &priorProxyTransfer{sender: Row(curr), receiver: c, donor: donor}, nil
}

func (p *priorProxyTransfer) check(ctx context.Context, q *sqlcgen.Queries, from EventWrite, collision bool) error {
	check, err := readTransfer(ctx, q, from, p.receiver.proxy, p.donor, collision)
	if err != nil {
		return err
	}
	if check != nil {
		check.backup = p.backup
		rows, err := check.previousRows(ctx, q)
		if err != nil {
			return err
		}
		ok, err := check.confirm(ctx, rows)
		if err != nil {
			return err
		}
		if ok && reflect.DeepEqual(check, p) {
			return nil
		}
	}
	return errors.New("身份冲突：代理纠错证据已变化，请重新预览")
}

// Protected snapshots have no database/sql connection. Parameterize
// every field, just as for the source CCS database. Verify both original
// imports in the very same history, including their persistent origin IDs.
const previousProxyRow = `SELECT 1 FROM usage_events u
JOIN event_origins o ON o.event_id=u.id
JOIN import_runs r ON r.id=o.import_run_id
WHERE u.id=? AND u.event_key=? AND u.app='claude-code' AND u.origin_rank=?
  AND u.ts_seconds=? AND u.ts_nanos=? AND u.model_raw=?
  AND u.session_id IS ? AND u.record_id IS ?
  AND u.input_tokens=? AND u.output_tokens=? AND u.cache_write_tokens=? AND u.cache_read_tokens=?
  AND o.id=? AND o.origin_kind='ccs_request' AND o.origin_key=u.event_key AND o.app=u.app
  AND r.id=? AND r.started_utc=? AND r.source_path=? AND r.status='committed'
  AND (SELECT value FROM history_meta WHERE key='created_utc')=?
  AND coalesce((SELECT max(id) FROM import_runs WHERE requests_updated>0),0)=?`

func proxyBackupArgs(r Row, a sqlcgen.ClaudeProxyTransferAuditRow) []any {
	nullable := func(s *string) any {
		if s == nil {
			return nil
		}
		return *s
	}
	return []any{r.ID, r.EventKey, r.OriginRank, r.TsSeconds, r.TsNanos, r.ModelRaw, nullable(r.SessionID), nullable(r.RecordID),
		r.InputTokens, r.OutputTokens, r.CacheWriteTokens, r.CacheReadTokens, a.OriginID, a.RunID, a.StartedUtc, a.SourcePath, a.Created, a.LastUpdate}
}

const previousProxyAliases = `SELECT a.created_generation, coalesce(b.identity_value,''), coalesce(b.created_generation,-1)
FROM event_aliases a LEFT JOIN event_aliases b ON b.event_id=?1
WHERE a.event_id=?2 AND a.app='claude-code' AND a.identity_scheme='claude-message' AND a.identity_value=?3
  AND (SELECT value FROM history_meta WHERE key=?4)=?5
  AND (SELECT count(*) FROM event_aliases WHERE event_id=?2)=1
  AND (SELECT count(*) FROM event_origins WHERE event_id=?1)=1
  AND (SELECT count(*) FROM event_origins WHERE event_id=?2)=?6
  AND (b.id IS NULL OR (b.app=a.app AND b.identity_scheme=a.identity_scheme))`

func (p *priorProxyTransfer) previousRows(ctx context.Context, q *sqlcgen.Queries) ([][]any, error) {
	c := p.receiver
	current := *c.native
	current.ID, current.EventKey = p.sender.ID, p.sender.EventKey
	var rows [][]any
	for _, r := range []Row{current, c.raw()} {
		model := r.ModelRaw
		if r.ID == p.sender.ID {
			model = p.sender.ModelRaw
		}
		a, err := q.ClaudeProxyTransferAudit(ctx, sqlcgen.ClaudeProxyTransferAuditParams{EventID: r.ID, OriginKey: r.EventKey, Model: &model})
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if r.ID == p.sender.ID && a.LastUpdate > a.RunID {
			return nil, nil
		}
		rows = append(rows, proxyBackupArgs(r, a))
	}
	return rows, nil
}

func (p *priorProxyTransfer) confirm(ctx context.Context, rows [][]any) (bool, error) {
	if len(rows) != 2 {
		return false, nil
	}
	c := p.receiver
	if err := acceptance.RecordPath("history_correction_proof", p.backup, nil); err != nil {
		return false, err
	}
	ok := false
	err := sqliteengine.WithProtectedSnapshot(ctx, p.backup, sqliteengine.FreezeOptions{ExactPath: true}, func(s *sqliteengine.Snapshot, _ sqliteengine.ProtectedSnapshotInfo) error {
		for _, args := range rows {
			matched := false
			if err := s.ForEachRow(previousProxyRow, args, func(*sqlite3.Stmt) error { matched = true; return nil }); err != nil || !matched {
				return err
			}
		}
		args := []any{c.id, p.sender.ID, c.values[0], claudeWinnerKey(p.sender.ID), c.winner, len(c.nativeKeys) + 1}
		aliases := 0
		err := s.ForEachRow(previousProxyAliases, args, func(st *sqlite3.Stmt) error {
			aliases++
			p.generation = st.ColumnInt64(0)
			if p.generation < 0 {
				return errProxySplit
			}
			wire, gen := st.ColumnText(1), st.ColumnInt64(2)
			if wire == "" && gen < 0 && nonempty(c.proxy.SessionID) {
				return nil
			}
			_, legacy, encoded := legacyPair(p.donor)
			if !encoded || wire != legacy || gen != c.generation || gen >= p.generation {
				return errProxySplit
			}
			return nil
		})
		if err != nil || aliases != 1 {
			return err
		}
		n := 0
		err = s.ForEachRow(`SELECT origin_key FROM event_origins WHERE event_id=? AND origin_kind='native_file' AND app='claude-code' ORDER BY origin_key`, []any{p.sender.ID}, func(st *sqlite3.Stmt) error {
			if n >= len(c.nativeKeys) || c.nativeKeys[n] != st.ColumnText(0) {
				return errProxySplit
			}
			n++
			return nil
		})
		ok = n == len(c.nativeKeys)
		return err
	})
	// A missing, unrelated, locked or damaged backup is never evidence.
	return err == nil && ok, ctx.Err()
}
