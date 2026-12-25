package history

import (
	"errors"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
)

func isQoderApp(app model.AgentKind) bool {
	return app == model.Qoder || app == model.QoderCN
}

func validateQoderWrite(w EventWrite) error {
	if w.Precedence != NativeLog || !nonempty(w.SessionID) || !nonempty(w.RecordID) {
		return errors.New("Qoder 会话记录缺少原生来源或身份")
	}
	e := model.UsageEvent{Agent: w.App, SessionID: *w.SessionID, RecordID: *w.RecordID}
	scheme, value, ok := e.NativeIdentity()
	if !ok || len(w.Aliases) != 1 || w.Aliases[0] != (EventAlias{App: w.App, Scheme: scheme, Value: value}) {
		return errors.New("Qoder 会话记录的身份证明不一致")
	}
	return nil
}

// classifyQoderRow updates an existing cumulative session ledger in place when
// timestamps/revisions and cumulative totals progress monotonically, keeps stale
// copies untouched, and rejects irreconcilable divergence as a conflict.
func classifyQoderRow(row Row, w EventWrite, old model.TokenCounts) WriteClass {
	rowMissing := row.ModelMissing != 0
	equal := rowContentEqual(row, w) && rowMissing == w.ModelMissing &&
		row.CwdEvidence == w.CWDEvidence && row.SourceUpdatedMs == w.SourceUpdatedMS
	shift := int64(w.Precedence) - row.OriginRank
	if equal {
		if shift > 0 {
			return Update
		}
		return Unchanged
	}
	if shift > 0 {
		return Update
	}
	if shift < 0 {
		return Conflict
	}

	rowTime := time.Unix(row.TsSeconds, row.TsNanos).UTC()
	incomingTime := w.TS.UTC()
	cmpTotal := w.Tokens.Total().Cmp(old.Total())
	revAdvance := w.SourceUpdatedMS > row.SourceUpdatedMs
	revOlder := w.SourceUpdatedMS < row.SourceUpdatedMs

	switch {
	case incomingTime.After(rowTime):
		if cmpTotal >= 0 && !revOlder {
			return Update
		}
		return Conflict
	case incomingTime.Equal(rowTime):
		if cmpTotal > 0 && !revOlder {
			return Update
		}
		if revAdvance && cmpTotal >= 0 {
			return Update
		}
		if cmpTotal == 0 && !revOlder {
			if (rowMissing && !w.ModelMissing) || (row.ProjectKey == nil && w.ProjectKey != nil) {
				return Update
			}
			if sameText(row.ProjectKey, w.ProjectKey) && row.ModelRaw == w.ModelRaw && rowMissing == w.ModelMissing &&
				w.SourceUpdatedMS == row.SourceUpdatedMs && old == w.Tokens {
				return Unchanged
			}
			return Conflict
		}
		if revOlder && cmpTotal <= 0 {
			return Stale
		}
		return Conflict
	default:
		if cmpTotal <= 0 && !revAdvance {
			return Stale
		}
		return Conflict
	}
}
