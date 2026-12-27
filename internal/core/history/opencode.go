package history

import (
	"context"
	"errors"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelid"
)

func validateOpenCode(w EventWrite) error {
	if !nonempty(w.SessionID) || !nonempty(w.RecordID) || w.SourceFile == "" || w.Precedence != NativeLog || w.Tokens == (model.TokenCounts{}) || w.SourceUpdatedMS < 0 {
		return errors.New("OpenCode 缺少有效请求或用量")
	}
	e := model.UsageEvent{Agent: w.App, SourcePath: w.SourceFile, SessionID: *w.SessionID, RecordID: *w.RecordID}
	scheme, id, ok := e.NativeIdentity()
	if !ok || w.EventKey != e.NativeSourceKey() || len(w.Aliases) != 1 || w.Aliases[0] != (EventAlias{App: w.App, Scheme: scheme, Value: id}) ||
		len(w.Origins) != 1 || w.Origins[0].Kind != "native_file" || w.Origins[0].Key != w.EventKey || w.ModelIdentity != modelid.MiMoIdentity(w.ModelRaw, w.ModelMissing) {
		return errors.New("OpenCode 请求身份或来源不一致")
	}
	return nil
}

func classifyOpenCode(row Row, w EventWrite) storedWriteDecision {
	d := storedWriteDecision{payload: w, class: Conflict}
	same := rowContentEqual(row, w) && row.ReasoningEffort == w.RequestSettings.ReasoningEffort
	if row.EventKey != w.EventKey {
		if same {
			d.class = Unchanged
		}
		return d
	}
	switch {
	case w.SourceUpdatedMS < row.SourceUpdatedMs:
		d.class = Stale
	case same && w.SourceUpdatedMS == row.SourceUpdatedMs:
		d.class = Unchanged
	case w.ModelMissing && row.ModelMissing == 0:
		// A transient partial rewrite must not erase previously verified data.
	default:
		d.class = Update
	}
	return d
}

func (s *WriteSummary) openCodeConflict(path, sid string) {
	if s.openCodeBlocked == nil {
		s.openCodeBlocked = map[string]bool{}
	}
	s.openCodeBlocked[sid] = true
	if s.OpenCodeConflicts == nil {
		s.OpenCodeConflicts = map[string]uint64{}
	}
	s.OpenCodeConflicts[path]++
}

// Prefer independent compaction events over a message fallback. Once
// details have been seen, pruning the upstream event stream must not bring
// the fallback back. A partial replacement leaves the old facts intact.
func writeOpenCode(ctx context.Context, q *sqlcgen.Queries, writes []EventWrite, gen uint64, summary *WriteSummary) (bool, error) {
	var compression []EventWrite
	var ordinary []EventWrite
	for _, w := range writes {
		if strings.HasPrefix(*w.RecordID, "c:") || strings.HasPrefix(*w.RecordID, "z:") {
			compression = append(compression, w)
		} else {
			ordinary = append(ordinary, w)
		}
	}
	if len(compression) == 0 {
		return writeEventsInTx(ctx, q, ordinary, gen, false, summary)
	}
	old, err := q.ListOpenCodeCompression(ctx)
	if err != nil {
		return false, err
	}
	details := map[string]bool{}
	fallback := map[string][]Row{}
	for _, stored := range old {
		if stored.SessionID == nil || stored.RecordID == nil {
			continue
		}
		sid := *stored.SessionID
		if strings.HasPrefix(*stored.RecordID, "z:") {
			details[sid] = true
		} else {
			fallback[sid] = append(fallback[sid], Row(stored))
		}
	}
	type group struct{ sid, path string }
	sums := map[group]model.TokenCounts{}
	for _, w := range compression {
		if strings.HasPrefix(*w.RecordID, "z:") {
			k := group{*w.SessionID, w.SourceFile}
			sums[k], err = sums[k].CheckedAdd(w.Tokens)
			if err != nil {
				return false, err
			}
			details[k.sid] = true
		}
	}
	for _, w := range compression {
		sid := *w.SessionID
		if strings.HasPrefix(*w.RecordID, "c:") {
			if !details[sid] {
				ordinary = append(ordinary, w)
			}
			continue
		}
		if rows := fallback[sid]; len(rows) > 0 {
			var total model.TokenCounts
			for _, row := range rows {
				t, err := row.TokensParsed()
				if err != nil {
					return false, err
				}
				total, err = total.CheckedAdd(t)
				if err != nil {
					return false, err
				}
			}
			if sums[group{sid, w.SourceFile}] != total {
				summary.openCodeConflict(w.SourceFile, *w.SessionID)
				continue
			}
			for _, row := range rows {
				for _, remove := range []func(context.Context, int64) error{q.RemoveEventOrigins, q.RemoveEventAliases, q.RemoveEvent} {
					if err := remove(ctx, row.ID); err != nil {
						return false, err
					}
				}
				summary.Deleted++
			}
			delete(fallback, sid)
		}
		ordinary = append(ordinary, w)
	}
	return writeEventsInTx(ctx, q, ordinary, gen, false, summary)
}
