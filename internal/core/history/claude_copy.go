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
	value := claudeCopyValue(w)
	parts := strings.Split(value, "|")
	e, ok := claudeRead(w)
	if !ok || len(parts) != 4 || strings.TrimSpace(parts[1]) == "" || strings.TrimSpace(parts[2]) == "" {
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
	seen := make(map[string]bool)
	for _, e := range events {
		if _, _, ok := e.CopyIdentity(); !ok {
			continue
		}
		scheme, value, strong := e.NativeIdentity()
		if !strong || seen[value] {
			continue
		}
		seen[value] = true
		if snap == nil {
			snap, err = d.ReadSnapshot(ctx)
			if err != nil {
				return nil, err
			}
		}
		id, err := snap.q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: e.Agent.String(), Scheme: scheme, Value: value})
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		after := ""
		for {
			keys, err := snap.q.ListClaudeOriginKeysAfter(ctx, sqlcgen.ListClaudeOriginKeysAfterParams{EventID: id, AfterKey: after, PageSize: 64})
			if err != nil {
				return nil, err
			}
			for _, key := range keys {
				if path, _, ok := claudePosition(key); ok {
					path = strings.ToLower(path)
					if result[path] == nil {
						result[path] = make(map[string]bool)
					}
					result[path][e.RecordID] = true
				}
			}
			if len(keys) < 64 {
				break
			}
			after = keys[len(keys)-1]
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
func obsoleteClaudeCopies(ctx context.Context, q *sqlcgen.Queries, writes []EventWrite, hold map[int]bool) ([]obsoleteClaudeCopy, error) {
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
		id, err := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: w.App.String(), Scheme: "claude-message", Value: *w.SessionID + "|" + *w.RecordID})
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		stored, err := q.GetEvent(ctx, id)
		if err != nil {
			return nil, err
		}
		if stored.OriginRank != int64(NativeLog) || !sameText(stored.SessionID, w.SessionID) {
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
		if decision.class != Update && (decision.class != Unchanged || copyValue == "") {
			continue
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
