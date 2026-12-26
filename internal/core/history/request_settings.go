package history

import (
	"context"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
)

func (w EventWrite) effortSource() int64 {
	if w.RequestSettings.ReasoningEffort != "" && (w.Precedence == CcsImport || w.effortFromCCS) {
		return 1
	}
	return 0
}

// A CCS observation and its native counterpart must agree on the model
// and usage. Cache write TTL splits are absent from CCS.
func matchingSettingsUsage(row Row, w EventWrite) bool {
	t, err := row.TokensParsed()
	return err == nil && row.ModelRaw == w.ModelRaw && t.Input == w.Tokens.Input &&
		t.Output == w.Tokens.Output && t.CacheRead == w.Tokens.CacheRead && t.CacheWrite == w.Tokens.CacheWrite
}

// Match an imported session against a native reply by both IDs. A time
// window, proxy token match or model name alone cannot assign settings.
func sameImportedReply(row Row, w EventWrite) bool {
	if w.Precedence != CcsImport || row.OriginRank != int64(NativeLog) || len(w.Aliases) != 1 {
		return false
	}
	session := &w
	if w.CCSSession != nil {
		session = w.CCSSession
	}
	return validCCSSession(session, w.Aliases[0]) && sameText(row.SessionID, session.SessionID) &&
		sameText(row.RecordID, session.RecordID) && matchingSettingsUsage(row, *session) && matchingSettingsUsage(row, w)
}

// Classify usage first. An exact replay may enrich an existing request
// without changing its identity, original observation or accounting.
func withRequestSettings(row Row, d storedWriteDecision) storedWriteDecision {
	w := &d.payload
	if w.App != model.ClaudeCode && w.App != model.Codex {
		return d
	}
	s := &w.RequestSettings
	// Native evidence supersedes a CCS effort. Never carry one across
	// a change to the model or token counts of the matched request.
	if row.EffortFromCcs != 0 && (w.Precedence == NativeLog && s.ReasoningEffort != "" ||
		d.class == Update && !matchingSettingsUsage(row, *w)) {
		row.ReasoningEffort = ""
	}
	switch d.class {
	case Update:
		if w.App != model.ClaudeCode || row.ModelRaw != w.ModelRaw || !row.compatibleSettings(*s) {
			return d
		}
	case Conflict:
		if w.App != model.ClaudeCode || s.ReasoningEffort == "" || !sameImportedReply(row, *w) {
			return d
		}
		fallthrough
	case Unchanged:
		if !row.canFillRequestSettings(*s) {
			return d
		}
		d.class, d.settingsOnly = Update, true
	default:
		return d
	}
	if s.SpeedTier == "" {
		s.SpeedTier = row.SpeedTier
	}
	if s.ReasoningEffort == "" {
		s.ReasoningEffort = row.ReasoningEffort
		w.effortFromCCS = row.EffortFromCcs != 0
	}
	return d
}

// A contradictory copy cannot supply the other half of a setting pair.
func (row Row) compatibleSettings(s model.RequestSettings) bool {
	return (row.SpeedTier == "" || s.SpeedTier == "" || row.SpeedTier == s.SpeedTier) &&
		(row.ReasoningEffort == "" || s.ReasoningEffort == "" || row.ReasoningEffort == s.ReasoningEffort)
}

func (row Row) canFillRequestSettings(s model.RequestSettings) bool {
	return row.compatibleSettings(s) && (row.SpeedTier == "" && s.SpeedTier != "" ||
		row.ReasoningEffort == "" && s.ReasoningEffort != "")
}

func setRequestSettings(ctx context.Context, q *sqlcgen.Queries, id int64, w EventWrite) error {
	return q.SetRequestSettings(ctx, sqlcgen.SetRequestSettingsParams{
		ID: id, SpeedTier: w.RequestSettings.SpeedTier, ReasoningEffort: w.RequestSettings.ReasoningEffort, EffortFromCcs: w.effortSource(),
	})
}
