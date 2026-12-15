package history

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
)

var errProxyPayload = errors.New("身份冲突：无法核实原生用量覆盖前的代理内容，请核对原始 CCS 数据")

func proxyProofKey(id int64) string {
	return "claude_proxy_proof:" + strconv.FormatInt(id, 10)
}

// Keep a digest of the actual CCS payload before a native winner replaces
// it. Quote each component independently, including IDs containing pipes.
// Parser revisions and processing time are not part of the source payload.
func proxyDigest(r Row) string {
	h := sha256.New()
	fmt.Fprintf(h, "%q %d %d %q %q %q %q %q %q %q", r.EventKey, r.TsSeconds, r.TsNanos,
		r.ModelRaw, queryText(r.SessionID, ""), queryText(r.RecordID, ""),
		r.InputTokens, r.OutputTokens, r.CacheWriteTokens, r.CacheReadTokens)
	return fmt.Sprintf("v1:%x", h.Sum(nil))
}

// A proxy with its own message ID can have an alias even when the
// request failed. Only attest a successful, actually stored payload.
// A stale reimport cannot replace a digest or attest a native winner.
func rememberDeclaredProxy(ctx context.Context, q *sqlcgen.Queries, id int64, w EventWrite) (bool, error) {
	if w.App != model.ClaudeCode || w.Precedence != CcsImport || !nonempty(w.RecordID) ||
		!w.successfulProxy() || w.EventKey != "ccs|claude|proxy|session:"+*w.RecordID {
		return false, nil
	}
	r, err := q.GetEvent(ctx, id)
	if err != nil || r.OriginRank != int64(CcsImport) || !rowContentEqual(Row(r), w) {
		return false, err
	}
	r.EventKey = w.EventKey
	key, digest := proxyProofKey(id), proxyDigest(Row(r))
	old, err := q.GetMeta(ctx, key)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if old == digest {
		return false, nil
	}
	return true, q.UpsertMeta(ctx, sqlcgen.UpsertMetaParams{Key: key, Value: digest})
}

func rememberProxy(ctx context.Context, q *sqlcgen.Queries, r Row) error {
	if r.App != model.ClaudeCode.String() || r.OriginRank != int64(CcsImport) || nonempty(r.RecordID) {
		return nil
	}
	if !strings.HasPrefix(r.EventKey, "ccs|claude|proxy|") {
		// A session imported first can keep the primary key even after
		// the proxy's usage has replaced its payload.
		key, err := q.FindClaudeProxyOrigin(ctx, r.ID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		r.EventKey = key
	}
	return q.UpsertMeta(ctx, sqlcgen.UpsertMetaParams{Key: proxyProofKey(r.ID), Value: proxyDigest(r)})
}

// A terminal can predate its first CCS proxy. Capture that first payload
// only when the original proxy link is created. A reimport, including one
// that changed the cache write, must never replace the proof.
func rememberIncomingProxy(ctx context.Context, q *sqlcgen.Queries, r Row, w EventWrite) error {
	if r.OriginRank != int64(NativeLog) || !w.successfulProxy() || !proxyReimportCandidate(w) ||
		len(w.Aliases) != 1 || !validCCSSession(w.CCSSession, w.Aliases[0]) ||
		!sameText(r.SessionID, w.CCSSession.SessionID) || !sameText(r.RecordID, w.CCSSession.RecordID) {
		return nil
	}
	if _, err := q.FindClaudeProxyOrigin(ctx, r.ID); !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	raw := simulateImportRow(r.ID, w.EventKey, w)
	if ok, err := legacyProxyMatches(raw, *w.CCSSession); err != nil || !ok {
		return err
	}
	return rememberProxy(ctx, q, raw)
}

func (p *ccsNativeLinks) canRestore(ctx context.Context, q *sqlcgen.Queries, raw Row, donor EventWrite) (bool, error) {
	digest, err := q.GetMeta(ctx, proxyProofKey(raw.ID))
	if err == nil {
		return digest == proxyDigest(raw), nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	// Before proxy digests, an owned initial reading proves the donor's
	// input, output and read buckets. A session missing cache creation does
	// not prove zero. Only an all-insert batch with a zero sum and no
	// subsequent audited update can do so.
	if !p.initialRead || !sameText(raw.SessionID, donor.SessionID) ||
		raw.CacheWriteTokens != "0" || donor.Tokens.CacheWrite != 0 {
		return false, nil
	}
	return proxyBatchProvesZero(ctx, q, raw)
}

func proxyBatchProvesZero(ctx context.Context, q *sqlcgen.Queries, raw Row) (bool, error) {
	return q.ClaudeProxyBatchWithoutCacheWrites(ctx, sqlcgen.ClaudeProxyBatchWithoutCacheWritesParams{
		EventID: raw.ID, OriginKey: raw.EventKey,
	})
}
