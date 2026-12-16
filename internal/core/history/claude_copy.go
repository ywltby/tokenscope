package history

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
)

func sameClaudeObservation(row Row, w EventWrite, t model.TokenCounts) bool {
	return sameText(row.RecordID, w.RecordID) && row.TsSeconds == w.TS.Unix() && row.TsNanos == int64(w.TS.Nanosecond()) && row.ModelRaw == w.ModelRaw && t == w.Tokens
}

func claudeCopyValue(w EventWrite) string {
	for _, a := range w.Aliases {
		if a.Scheme == "claude-copy" {
			return a.Value
		}
	}
	return ""
}

func validClaudeCopy(w EventWrite) bool {
	e, ok := claudeRead(w)
	return ok && matchesClaudeCopy(e, claudeCopyValue(w))
}

func matchesClaudeCopy(e model.UsageEvent, value string) bool {
	parts := strings.Split(value, "|")
	if len(parts) != 4 || strings.TrimSpace(parts[1]) == "" || strings.TrimSpace(parts[2]) == "" {
		return false
	}
	e.ClaudeCopy = &model.ClaudeCopyEvidence{RequestID: parts[1], UUID: parts[2]}
	_, proof, ok := e.CopyIdentity()
	return ok && proof == value
}

// ClaudeCompanions returns only the prior source positions of messages being
// read now. The caller intersects them with the current discovery results.
// A path from history alone must never cause file access.
func (d *DB) ClaudeCompanions(ctx context.Context, events []model.UsageEvent) (result map[string]map[string]bool, err error) {
	var snap *ReadSnapshot
	defer func() {
		if snap != nil {
			err = errors.Join(err, snap.Close())
		}
	}()
	result = make(map[string]map[string]bool)
	seen := make(map[sqlcgen.FindEventByAliasParams]bool)
	loaded := make(map[int64]bool)
	lookup := func(scheme, value, record string) error {
		alias := sqlcgen.FindEventByAliasParams{App: model.ClaudeCode.String(), Scheme: scheme, Value: value}
		if seen[alias] {
			return nil
		}
		seen[alias] = true
		if snap == nil {
			snap, err = d.ReadSnapshot(ctx)
			if err != nil {
				return err
			}
		}
		id, err := snap.q.FindEventByAlias(ctx, alias)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if loaded[id] {
			return nil
		}
		loaded[id] = true
		after := ""
		for {
			keys, err := snap.q.ListNativeOriginKeysAfter(ctx, sqlcgen.ListNativeOriginKeysAfterParams{EventID: id, App: model.ClaudeCode.String(), AfterKey: after, PageSize: 64})
			if err != nil {
				return err
			}
			for _, key := range keys {
				if path, _, ok := claudePosition(key); ok {
					path = strings.ToLower(path)
					if result[path] == nil {
						result[path] = make(map[string]bool)
					}
					result[path][record] = true
				}
			}
			if len(keys) < 64 {
				break
			}
			after = keys[len(keys)-1]
		}
		return nil
	}
	for _, e := range events {
		if e.Agent != model.ClaudeCode {
			continue
		}
		scheme, value, strong := e.NativeIdentity()
		if !strong {
			continue
		}
		// A message can advance without a UUID or a request ID. Its own
		// identity is sufficient for a reread, never for a cross-session merge.
		if err := lookup(scheme, value, e.RecordID); err != nil {
			return nil, err
		}
		// The old spelling is a hint to reread enabled companions only.
		// The writer separately proves membership before any correction.
		if strings.Contains(e.SessionID, "|") && !strings.Contains(e.RecordID, "|") {
			if err := lookup(scheme, e.SessionID+"|"+e.RecordID, e.RecordID); err != nil {
				return nil, err
			}
		}
		if scheme, value, ok := e.CopyIdentity(); ok {
			// A new terminal can join a different, unchanged group.
			if err := lookup(scheme, value, e.RecordID); err != nil {
				return nil, err
			}
		}
	}
	return result, nil
}

type obsoleteClaudeCopy struct {
	id    int64
	value string
}

// A historical copy key only proves a past observation. Before retargeting
// even one link, compare the current terminal against every durable member.
func mayMergeClaude(ctx context.Context, q *sqlcgen.Queries, rows []Row, w EventWrite) (bool, error) {
	if !validClaudeCopy(w) {
		return false, nil
	}
	proof := claudeCopyValue(w)
	reads := map[string]EventWrite{*w.SessionID: w}
	for _, v := range w.ClaudeObservations {
		if !nativeClaude(v) || claudeCopyValue(v) != proof || !validClaudeCopy(v) {
			continue
		}
		if _, exists := reads[*v.SessionID]; !exists {
			reads[*v.SessionID] = v
		}
	}
	for _, row := range rows {
		if row.OriginRank != int64(NativeLog) {
			continue
		}
		if !nonempty(row.SessionID) {
			return false, nil
		}
		v, ok := reads[*row.SessionID]
		if !ok {
			aliases, err := q.ListClaudeCopyAliases(ctx, row.ID)
			if err != nil {
				return false, err
			}
			tokens, err := row.TokensParsed()
			if err != nil {
				return false, err
			}
			if !slices.Contains(aliases, proof) || !sameClaudeObservation(row, w, tokens) {
				return false, nil
			}
			continue
		}
		v.ClaudeObservations = w.ClaudeObservations
		d, err := selectClaudeWinner(ctx, q, row, v, false)
		if err != nil {
			return false, err
		}
		if d.unprovenClaude || d.class == Stale {
			return false, nil
		}
	}
	return true, nil
}

// Compute obsolete aliases against the pre-write snapshot. A later terminal
// may displace a partial record after a copy in another session has already
// been discovered. Their write order must not affect the identity decision.
func obsoleteClaudeCopies(ctx context.Context, q *sqlcgen.Queries, writes []EventWrite, hold map[int]bool, owners []claudeMessageOwner) ([]obsoleteClaudeCopy, error) {
	var drops []obsoleteClaudeCopy
	seen := make(map[obsoleteClaudeCopy]bool)
	drop := func(id int64, value string) {
		key := obsoleteClaudeCopy{id, value}
		if !seen[key] {
			seen[key] = true
			drops = append(drops, key)
		}
	}
	for i, w := range writes {
		if !nativeClaude(w) || hold[i] {
			continue
		}
		copyValue := claudeCopyValue(w)
		if copyValue != "" {
			if !validClaudeCopy(w) {
				return nil, errors.New("Claude Code 副本证据与实际用量不符")
			}
			owner, err := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: w.App.String(), Scheme: "claude-copy", Value: copyValue})
			if err == nil {
				stored, err := q.GetEvent(ctx, owner)
				if err != nil {
					return nil, err
				}
				old, err := Row(stored).TokensParsed()
				if err != nil {
					return nil, err
				}
				if !sameClaudeObservation(Row(stored), w, old) {
					drop(owner, copyValue)
				}
			} else if !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
		}
	}
	for _, owner := range owners {
		// Multiple destinations are handled atomically by the fork plan.
		if len(owner.indexes) != 1 || hold[owner.indexes[0]] {
			continue
		}
		id, w := owner.id, writes[owner.indexes[0]]
		copyValue := claudeCopyValue(w)
		stored, err := q.GetEvent(ctx, id)
		if err != nil {
			return nil, err
		}
		if stored.OriginRank != int64(NativeLog) {
			continue
		}
		aliases, err := q.ListClaudeCopyAliases(ctx, id)
		if err != nil {
			return nil, err
		}
		if len(aliases) == 0 || len(aliases) == 1 && aliases[0] == copyValue {
			continue
		}
		decision, err := selectClaudeWinner(ctx, q, Row(stored), w, false)
		if err != nil {
			return nil, err
		}
		if decision.unprovenClaude || decision.claudeWinner != w.EventKey || (decision.class != Update && decision.class != Unchanged) {
			continue
		}
		if copyValue == "" {
			// An unchanged payload can have a new winning position without
			// a UUID. A lone winner supersedes the old proof. A partial replay
			// cannot withdraw proof on behalf of other, unread sessions.
			links, err := q.CountClaudeLinks(ctx, id)
			if err != nil {
				return nil, err
			}
			if links.Messages != 1 {
				continue
			}
		}
		for _, value := range aliases {
			if value != copyValue {
				drop(id, value)
			}
		}
	}
	return drops, nil
}

func retireClaudeCopies(ctx context.Context, q *sqlcgen.Queries, found []obsoleteClaudeCopy) error {
	for _, copy := range found {
		n, err := q.RemoveClaudeCopyAlias(ctx, sqlcgen.RemoveClaudeCopyAliasParams{EventID: copy.id, IdentityValue: copy.value})
		if err != nil {
			return err
		}
		if n != 1 {
			return errNeedsCorrectionBackup
		}
	}
	return nil
}
