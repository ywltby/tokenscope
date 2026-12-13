package history

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
)

// The old wire groups candidates only. Keep each exact tuple to check
// which messages were actually read when the stored payload has advanced.
type workBuddyWire struct {
	app    model.AgentKind
	ts     time.Time
	tokens model.TokenCounts
	fields string
}

type workBuddyBatch map[workBuddyWire][]model.UsageEvent

func workBuddyKey(e model.UsageEvent) workBuddyWire {
	return workBuddyWire{e.Agent, e.TS.UTC(), e.TokenCounts(), e.Model + "\x1f" + e.SessionID + "\x1f" + e.RecordID}
}

func workBuddyReadings(writes []EventWrite) workBuddyBatch {
	var batch workBuddyBatch
	for _, w := range writes {
		if (w.App != model.WorkBuddy && w.App != model.WorkBuddyAI) || !mayHaveMergedAliases(w) {
			continue
		}
		e, ok := rankedObservation(w)
		if !ok || e.SessionID == "" || e.RecordID == "" {
			continue
		}
		add := func(v model.UsageEvent) {
			if v.Agent != w.App || v.SessionID != e.SessionID || v.RecordID != e.RecordID || v.SourcePath == "" || !v.HasFingerprintSeparator() {
				return
			}
			if batch == nil {
				batch = make(workBuddyBatch)
			}
			k := workBuddyKey(v)
			if batch.contains(v) {
				return
			}
			batch[k] = append(batch[k], v)
		}
		add(e)
		for _, v := range w.WorkBuddyObservations {
			add(v)
		}
	}
	return batch
}

func (batch workBuddyBatch) contains(e model.UsageEvent) bool {
	for _, v := range batch[workBuddyKey(e)] {
		if v.SessionID == e.SessionID && v.RecordID == e.RecordID && v.Model == e.Model {
			return true
		}
	}
	return false
}

// An earlier split could leave the old framed position with the other
// message. Look only at the owners of matching messages in this batch.
func (batch workBuddyBatch) strandedOwner(ctx context.Context, q *sqlcgen.Queries, keeper int64, reads []model.UsageEvent) (int64, error) {
	var found int64
	for _, v := range reads {
		for _, peer := range batch[workBuddyKey(v)] {
			if peer.SessionID == v.SessionID && peer.RecordID == v.RecordID {
				continue
			}
			scheme, value, _ := peer.NativeIdentity()
			id, err := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: v.Agent.String(), Scheme: scheme, Value: value})
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return 0, err
			}
			if id == keeper || id == found {
				continue
			}
			row, err := q.GetEvent(ctx, id)
			if err != nil {
				return 0, err
			}
			anchor, valid := storedPosition(peer, row.EventKey)
			if !valid || anchor.LegacyNativeSourceKey() != row.EventKey {
				continue
			}
			var owns bool
			err = visitNativeOrigins(ctx, q, id, v.Agent, func(key string) bool {
				_, owns = verifiedPosition(v, key)
				return !owns
			})
			if err != nil {
				return 0, err
			}
			if owns {
				if found != 0 {
					return 0, errors.New("历史请求的来源指向多个事件，取消拆分")
				}
				found = id
			}
		}
	}
	return found, nil
}

// Recheck backed-up splits in the transaction before any terminal can
// overwrite the only unframed observation on a directly upgraded row.
func splitWorkBuddyBatch(ctx context.Context, q *sqlcgen.Queries, writes []EventWrite, allowed map[int]bool, summary *WriteSummary) (bool, error) {
	if len(allowed) == 0 {
		return false, nil
	}
	batch := workBuddyReadings(writes)
	if len(batch) == 0 {
		return false, nil
	}
	type split struct {
		index    int
		conflict pairConflict
	}
	var plan []split
	for i, w := range writes {
		if !allowed[i] || (w.App != model.WorkBuddy && w.App != model.WorkBuddyAI) || !mayHaveMergedAliases(w) {
			continue
		}
		p, err := collidedFingerprint(ctx, q, w, batch)
		if err != nil {
			return false, err
		}
		if p.winner != "" {
			plan = append(plan, split{i, p})
		}
	}
	for _, s := range plan {
		if err := s.conflict.split(ctx, q, writes[s.index], summary); err != nil {
			return false, err
		}
	}
	return len(plan) > 0, nil
}
