package history

import (
	"cmp"
	"encoding/json"
	"errors"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
)

func isQoderApp(app model.AgentKind) bool {
	return app == model.Qoder || app == model.QoderCN
}

func validateQoderWrite(w EventWrite) error {
	if w.ObservedRequests < 0 {
		return errors.New("Qoder 请求计数无效")
	}
	if w.Precedence != NativeLog || !nonempty(w.SessionID) || !nonempty(w.RecordID) {
		return errors.New("Qoder 会话记录缺少原生来源或身份")
	}
	e := model.UsageEvent{Agent: w.App, SessionID: *w.SessionID, RecordID: *w.RecordID}
	if w.RequestUsage != "" {
		e.ObservedRequests = w.ObservedRequests
		e.InputTokens, e.OutputTokens = w.Tokens.Input, w.Tokens.Output
		e.CacheWriteTokens, e.CacheReadTokens = w.Tokens.CacheWrite, w.Tokens.CacheRead
		if err := e.LoadSessionUsage(w.RequestUsage); err != nil {
			return err
		}
	}
	scheme, value, ok := e.NativeIdentity()
	if !ok || len(w.Aliases) != 1 || w.Aliases[0] != (EventAlias{App: w.App, Scheme: scheme, Value: value}) {
		return errors.New("Qoder 会话记录的身份证明不一致")
	}
	return nil
}

// On an unchanged ledger the same transcript may be completed after the
// initial scan. Never replace a previously observed ID or measured count.
func extendsRequestUsage(row Row, w EventWrite) bool {
	if row.EventKey != w.EventKey || w.RequestUsage == "" {
		return false
	}
	if row.RequestUsage == "" {
		return true // First scan with per-request evidence, including v11 upgrades.
	}
	var old, next []model.SessionRequest
	if json.Unmarshal([]byte(row.RequestUsage), &old) != nil || json.Unmarshal([]byte(w.RequestUsage), &next) != nil || len(old) > len(next) {
		return false
	}
	for i, r := range old {
		n := next[i]
		if !r.TS.IsZero() && !r.TS.Equal(n.TS) {
			return false
		}
		if r.Model != "" && r.Model != n.Model || r.Known && (!n.Known || r.Counts() != n.Counts()) {
			return false
		}
		if r.Prompt != 0 && r.Prompt != n.Prompt && !(n.Known && r.Prompt == n.Counts().PromptTokens()) {
			return false
		}
	}
	return true
}

// classifyQoderRow updates an existing cumulative session ledger in place when
// timestamps/revisions and cumulative totals progress monotonically, keeps stale
// copies untouched, and rejects irreconcilable divergence as a conflict.
func classifyQoderRow(row Row, w EventWrite, old model.TokenCounts) WriteClass {
	if int64(w.Precedence) > row.OriginRank {
		return Update
	}
	if int64(w.Precedence) < row.OriginRank {
		return Conflict
	}
	clock := w.TS.Compare(time.Unix(row.TsSeconds, row.TsNanos))
	revision := cmp.Compare(w.SourceUpdatedMS, row.SourceUpdatedMs)
	total := w.Tokens.Total().Cmp(old.Total())
	switch {
	case clock < 0 || revision < 0:
		if clock <= 0 && revision <= 0 && total <= 0 {
			return Stale
		}
		return Conflict
	case total < 0:
		return Conflict
	case w.ObservedRequests < row.ObservedRequests:
		// A partial transcript cannot replace a more complete accepted count.
		return Conflict
	case clock > 0 || revision > 0 || total > 0:
		return Update
	}

	// At the same time, revision and total, a copy may only fill gaps.
	// Equal totals alone do not prove equal billing buckets.
	missing := row.ModelMissing != 0
	addsCount := w.ObservedRequests > row.ObservedRequests
	addsDetails := row.RequestUsage != w.RequestUsage
	if addsDetails && !extendsRequestUsage(row, w) {
		return Conflict
	}
	addsModel := addsDetails || missing && (row.ModelRaw == model.UnknownModel && w.ModelRaw != model.UnknownModel ||
		!w.ModelMissing || row.ObservedRequests == 0 && addsCount)
	addsProject := row.ProjectKey == nil && w.ProjectKey != nil
	if old != w.Tokens || (!addsModel && (row.ModelRaw != w.ModelRaw || missing != w.ModelMissing)) ||
		(!addsProject && !sameText(row.ProjectKey, w.ProjectKey)) ||
		(row.SessionInitialCwd != nil && !sameText(row.SessionInitialCwd, w.SessionInitialCWD)) ||
		(row.EventCwd != nil && !sameText(row.EventCwd, w.EventCWD)) {
		return Conflict
	}
	if addsCount || addsModel || addsProject {
		return Update
	}
	return Unchanged
}
