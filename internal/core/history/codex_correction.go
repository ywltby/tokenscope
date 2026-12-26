package history

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
)

// writeCollectedEventsInTx adds the weak Codex model-only upgrade between
// collection and ordinary identity processing. Import and legacy migrations
// intentionally continue to use writeEventsInTx without candidate matching.
func writeCollectedEventsInTx(ctx context.Context, q *sqlcgen.Queries, writes []EventWrite, generation uint64,
	allowProofCorrection map[int]bool, persistedMax *int64, summary *WriteSummary, holdClaude map[int]bool) (bool, error) {
	changed, err := splitWorkBuddyBatch(ctx, q, writes, allowProofCorrection, summary)
	if err != nil {
		return false, err
	}
	for i, w := range writes {
		if holdClaude[i] {
			summary.rejectClaude(w)
			continue
		}
		if conflict, err := collidedPair(ctx, q, w, nil); err != nil {
			return false, err
		} else if conflict.owner != 0 {
			if conflict.winner == "" {
				summary.rejectNative(w)
				continue
			}
			if !allowProofCorrection[i] {
				return false, errNeedsCorrectionBackup
			}
			if err := conflict.split(ctx, q, w, summary); err != nil {
				return false, err
			}
			changed = true
		} else if weakCodex(w) && w.Precedence == NativeLog {
			next, handled, corrected, err := correctCollectedCodexModel(ctx, q, w, generation, summary)
			if err != nil {
				return false, err
			}
			if handled {
				changed = changed || corrected
				continue
			}
			w = next
		}
		wrote, err := writeEventsWithProof(ctx, q, []EventWrite{w}, generation, allowProofCorrection[i], persistedMax, summary)
		if err != nil {
			return false, err
		}
		changed = changed || wrote
	}
	return changed, nil
}

// The caller validated the complete batch before starting its transaction.
// The two privileged paths are a replay of an already corrected fact or a
// uniquely proven v1 native row. Neither path may reassign someone else's proof.
func correctCollectedCodexModel(ctx context.Context, q *sqlcgen.Queries, w EventWrite, generation uint64,
	summary *WriteSummary) (next EventWrite, handled, changed bool, err error) {
	rows, _, err := readHits(ctx, q, w)
	if err != nil {
		return w, false, false, err
	}
	if len(rows) > 1 {
		return w, false, false, errors.New("身份冲突：同一 Codex 请求的身份分别指向不同事实")
	}
	if len(rows) == 1 {
		old := rows[0]
		if old.OriginRank == int64(NativeLog) && old.ParserRevision == ParserRevision && old.ModelRaw != w.ModelRaw {
			// Holding the model columns constant isolates all the immutable
			// fact evidence; ordinary writing still checks identities.
			replay := w
			replay.ModelRaw, replay.ModelIdentity = old.ModelRaw, old.ModelIdentity
			if rowContentEqual(old, replay) {
				return replay, false, false, nil
			}
		}
	}
	if !nonempty(w.SessionID) {
		return w, false, false, nil
	}
	p := eventParams(0, w, ParserRevision)
	candidates, err := q.FindOldCodexModelCandidates(ctx, sqlcgen.FindOldCodexModelCandidatesParams{
		SessionID: p.SessionID, TsSeconds: p.TsSeconds, TsNanos: p.TsNanos, ModelRaw: p.ModelRaw,
		InputTokens: p.InputTokens, OutputTokens: p.OutputTokens, CacheWriteTokens: p.CacheWriteTokens,
		CacheReadTokens: p.CacheReadTokens, ProjectKey: p.ProjectKey, SessionInitialCwd: p.SessionInitialCwd, EventCwd: p.EventCwd,
	})
	if err != nil || len(candidates) == 0 {
		return w, false, false, err
	}
	if len(candidates) > 1 {
		summary.AmbiguousModels++
		return w, true, false, nil
	}
	id := candidates[0]
	if len(rows) == 1 && rows[0].ID != id {
		return w, false, false, errors.New("身份冲突：Codex 新模型身份与旧模型候选分别指向不同事实")
	}
	for _, o := range w.Origins {
		owner, err := q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: o.Kind, OriginKey: o.Key})
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return w, false, false, err
		case owner != id:
			return w, false, false, errors.New("来源记录冲突：Codex 模型纠正的来源已指向另一事实")
		}
	}
	if err := q.UpdateCodexModelOnly(ctx, sqlcgen.UpdateCodexModelOnlyParams{
		ID: id, ModelRaw: w.ModelRaw, ModelIdentity: w.ModelIdentity, ParserRevision: ParserRevision,
	}); err != nil {
		return w, false, false, err
	}
	if err := fillCodexSettings(ctx, q, id, w); err != nil {
		return w, false, false, err
	}
	for _, a := range w.Aliases {
		params := sqlcgen.FindEventByAliasParams{App: a.App.String(), Scheme: a.Scheme, Value: a.Value}
		added, err := q.AddAlias(ctx, sqlcgen.AddAliasParams{
			EventID: id, App: params.App, Scheme: params.Scheme, Value: params.Value, CreatedGeneration: int64(generation),
		})
		if err != nil {
			return w, false, false, err
		}
		owner, err := q.FindEventByAlias(ctx, params)
		if err != nil {
			return w, false, false, err
		}
		if owner != id {
			return w, false, false, fmt.Errorf("模型纠正别名已绑定其他事件 %d，不能改绑", owner)
		}
		summary.AliasesAdded += uint64(added)
	}
	summary.ModelsCorrected++
	summary.Updated++
	return w, true, true, nil
}

func fillCodexSettings(ctx context.Context, q *sqlcgen.Queries, id int64, w EventWrite) error {
	s := w.CodexSettings
	if s.SpeedTier == "" && s.ReasoningEffort == "" {
		return nil
	}
	return q.FillCodexSettings(ctx, sqlcgen.FillCodexSettingsParams{
		ID: id, CodexSpeedTier: s.SpeedTier, CodexReasoningEffort: s.ReasoningEffort,
	})
}
