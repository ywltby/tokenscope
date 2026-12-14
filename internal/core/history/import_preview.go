package history

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
)

// ImportClasses describes one read-only history snapshot. The generation
// token belongs to exactly the data used for both event and rollup decisions.
type ImportClasses struct {
	Generation uint64
	Events     []WriteClass
	Rollups    []RollupClass
}

func (h *DB) ClassifyImport(ctx context.Context, writes []EventWrite, rollups []DailyRollupWrite) (ImportClasses, error) {
	s, err := h.ReadSnapshot(ctx)
	if err != nil {
		return ImportClasses{}, err
	}
	defer s.Close()
	return s.ClassifyImport(ctx, writes, rollups)
}

// ClassifyImport pins classification to the snapshot used to select donors.
func (s *ReadSnapshot) ClassifyImport(ctx context.Context, writes []EventWrite, rollups []DailyRollupWrite) (ImportClasses, error) {
	generation, err := s.Generation(ctx)
	if err != nil {
		return ImportClasses{}, err
	}
	out := ImportClasses{Generation: generation, Events: make([]WriteClass, 0, len(writes)), Rollups: make([]RollupClass, 0, len(rollups))}
	states := make(map[int64]Row)
	keys := make(map[string]int64)
	origins := make(map[[2]string]int64)
	aliases := make(map[EventAlias]int64)
	var next int64 = -1
	for _, w := range writes {
		if err := validateWrite(w); err != nil {
			return ImportClasses{}, err
		}
		rows, byCopy, err := readHits(ctx, s.q, w)
		if err != nil {
			return ImportClasses{}, err
		}
		if proxyReimportCandidate(w) {
			u, err := reimportProxy(ctx, s.q, w, rows)
			if err != nil {
				return ImportClasses{}, err
			}
			if u.revoke {
				rows = rows[:1]
			} else if u.proxyID != 0 {
				rows = rows[1:]
				keys[w.EventKey] = u.alias.EventID
			}
		}
		var hit int64
		add := func(id int64) error {
			if id == 0 || !writeAllowed(states[id], w) {
				return nil
			}
			if current := states[id]; current.App != w.App.String() {
				return errors.New("事件身份指向其他应用")
			}
			if hit != 0 && id != hit {
				// The pinned preview resolves an exact primary key before
				// testing donated evidence. A conflicting origin is a
				// more useful diagnosis than a generic identity mismatch.
				if err := previewPrimaryOriginConflict(ctx, s.q, w, rows, states, keys, origins); err != nil {
					return err
				}
				return errors.New("身份冲突：多个身份分别指向不同事件")
			}
			hit = id
			return nil
		}
		for _, row := range rows {
			if _, simulated := states[row.ID]; !simulated {
				states[row.ID] = row
			}
			if err := add(row.ID); err != nil {
				return ImportClasses{}, err
			}
		}
		if err := add(keys[w.EventKey]); err != nil {
			return ImportClasses{}, err
		}
		for _, o := range w.Origins {
			if err := add(origins[[2]string{o.Kind, o.Key}]); err != nil {
				return ImportClasses{}, err
			}
		}
		for _, a := range w.Aliases {
			if err := add(aliases[a]); err != nil {
				return ImportClasses{}, err
			}
		}

		class := Insert
		if hit != 0 {
			class, err = classifyRow(states[hit], w, byCopy)
		} else if len(w.Aliases) == 0 {
			var overlap bool
			overlap, err = hasOverlap(ctx, s.q, w)
			if overlap {
				class = OverlapCandidate
			}
		}
		if err != nil {
			return ImportClasses{}, err
		}
		out.Events = append(out.Events, class)
		if class == OverlapCandidate {
			continue
		}
		if class == Insert {
			hit, next = next, next-1
			keys[w.EventKey] = hit
			states[hit] = simulateImportRow(hit, w.EventKey, w)
		} else if class == Update {
			states[hit] = simulateImportRow(hit, states[hit].EventKey, w)
		}
		// A non-insert still contributes evidence, never another event key.
		for _, o := range w.Origins {
			origins[[2]string{o.Kind, o.Key}] = hit
		}
		for _, a := range w.Aliases {
			aliases[a] = hit
		}
	}

	for _, rollup := range rollups {
		class, err := classifyRollup(ctx, s.q, rollup)
		if err != nil {
			return ImportClasses{}, err
		}
		out.Rollups = append(out.Rollups, class)
	}
	return out, nil
}

// previewPrimaryOriginConflict improves only diagnostics for a conflict the
// caller already found. An exact primary key plus a different origin owner
// must be present. No alternative hit, class or simulated write is admitted.
func previewPrimaryOriginConflict(ctx context.Context, q *sqlcgen.Queries, w EventWrite, rows []Row,
	states map[int64]Row, keys map[string]int64, origins map[[2]string]int64) error {
	primary := keys[w.EventKey]
	if row := states[primary]; primary == 0 || row.EventKey != w.EventKey || !writeAllowed(row, w) {
		primary = 0
		for _, row := range rows {
			if current, ok := states[row.ID]; ok {
				row = current
			}
			if row.EventKey == w.EventKey && writeAllowed(row, w) {
				primary = row.ID
				break
			}
		}
	}
	if primary == 0 {
		return nil
	}
	mirror := codexMirror(w)
	for _, origin := range w.Origins {
		if mirror != nil && mirror.Kind == origin.Kind && mirror.Key == origin.Key {
			continue
		}
		owner := origins[[2]string{origin.Kind, origin.Key}]
		if owner == 0 {
			var err error
			owner, err = q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: origin.Kind, OriginKey: origin.Key})
			switch {
			case errors.Is(err, sql.ErrNoRows):
				continue
			case err != nil:
				return err
			}
		}
		if owner != primary {
			return fmt.Errorf("来源记录冲突：o|%s|%s 已绑定其他事实，提交将整批失败", origin.Kind, origin.Key)
		}
	}
	return nil
}

func simulateImportRow(id int64, key string, w EventWrite) Row {
	p := eventParams(id, w, ParserRevision)
	return Row{ID: id, EventKey: key, App: p.App, TsSeconds: p.TsSeconds, TsNanos: p.TsNanos, ModelRaw: p.ModelRaw,
		ModelIdentity: p.ModelIdentity, IdentityRevision: p.IdentityRevision, SessionID: p.SessionID, RecordID: p.RecordID,
		ProjectKey: p.ProjectKey, SessionInitialCwd: p.SessionInitialCwd, EventCwd: p.EventCwd, InputTokens: p.InputTokens,
		OutputTokens: p.OutputTokens, CacheWriteTokens: p.CacheWriteTokens, CacheReadTokens: p.CacheReadTokens, OriginRank: p.OriginRank,
		ObservedAtUtc: p.ObservedAtUtc, ObservedAtSeconds: p.ObservedAtSeconds, ObservedAtNanos: p.ObservedAtNanos,
		ParserRevision: p.ParserRevision, CacheWrite5m: p.CacheWrite5m, CacheWrite1h: p.CacheWrite1h}
}
