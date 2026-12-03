package history

import (
	"context"
	"errors"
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
		var hit int64
		add := func(id int64) error {
			if id == 0 || !writeAllowed(states[id], w) {
				return nil
			}
			if current := states[id]; current.App != w.App.String() {
				return errors.New("事件身份指向其他应用")
			}
			if hit != 0 && id != hit {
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

func simulateImportRow(id int64, key string, w EventWrite) Row {
	p := eventParams(id, w, ParserRevision)
	return Row{ID: id, EventKey: key, App: p.App, TsSeconds: p.TsSeconds, TsNanos: p.TsNanos, ModelRaw: p.ModelRaw,
		ModelIdentity: p.ModelIdentity, IdentityRevision: p.IdentityRevision, SessionID: p.SessionID, RecordID: p.RecordID,
		ProjectKey: p.ProjectKey, SessionInitialCwd: p.SessionInitialCwd, EventCwd: p.EventCwd, InputTokens: p.InputTokens,
		OutputTokens: p.OutputTokens, CacheWriteTokens: p.CacheWriteTokens, CacheReadTokens: p.CacheReadTokens, OriginRank: p.OriginRank,
		ObservedAtUtc: p.ObservedAtUtc, ObservedAtSeconds: p.ObservedAtSeconds, ObservedAtNanos: p.ObservedAtNanos,
		ParserRevision: p.ParserRevision, CacheWrite5m: p.CacheWrite5m, CacheWrite1h: p.CacheWrite1h}
}
