package history

import (
	"context"
	"database/sql"
	"errors"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/source/mimo"
)

func putMiMoWorkspace(ctx context.Context, q *sqlcgen.Queries, w EventWrite) error {
	p := sqlcgen.PutMiMoWorkspaceParams{SourceKey: w.EventKey, RequestKey: w.Aliases[0].Value, SourceID: w.MiMoSource, SessionID: *w.SessionID, RecordID: *w.RecordID, ActorScope: w.MiMoDirectoryScope, CreatedMs: w.TS.UnixMilli(), UpdatedMs: w.SourceUpdatedMS}
	if w.MiMoZeroDirectory {
		p.ZeroCwd = *w.EventCWD
		p.ZeroBase = w.MiMoSessionDirectory
	}
	return q.PutMiMoWorkspace(ctx, p)
}

// Group withdrawals so a long import only replays each affected session once.
type miMoRepairs map[sqlcgen.ReadMiMoSessionDirectoryParams]map[string]sqlcgen.MimoWorkspace

func (r miMoRepairs) withdraw(ctx context.Context, q *sqlcgen.Queries, source string) error {
	w, err := q.MiMoWorkspace(ctx, source)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	key := sqlcgen.ReadMiMoSessionDirectoryParams{SourceID: w.SourceID, SessionID: w.SessionID}
	if r[key] == nil {
		r[key] = make(map[string]sqlcgen.MimoWorkspace)
	}
	r[key][w.RecordID] = w
	return q.RemoveMiMoWorkspace(ctx, source)
}

func (r miMoRepairs) apply(ctx context.Context, q *sqlcgen.Queries, summary *WriteSummary) (bool, error) {
	changed := false
	for key, lost := range r {
		dir, err := q.ReadMiMoSessionDirectory(ctx, key)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		replay := mimo.NewWorkspaceReplay(key.SessionID, dir)
		p := sqlcgen.MiMoSessionWorkspacesParams{SourceID: key.SourceID, SessionID: key.SessionID}
		for {
			rows, err := q.MiMoSessionWorkspaces(ctx, p)
			if err != nil {
				return false, err
			}
			for _, w := range rows {
				if err := ctx.Err(); err != nil {
					return false, err
				}
				p.AfterMs, p.AfterID = w.CreatedMs, w.RecordID
				cwd := w.ZeroCwd
				if cwd != "" && w.ZeroBase != dir {
					continue
				}
				if w.EventID == nil && cwd == "" {
					continue
				}
				if w.CwdEvidence != nil && *w.CwdEvidence == "direct" && w.EventCwd != nil {
					cwd = *w.EventCwd
				}
				basis, cwdLost := lost[w.CwdMessageID]
				root, rootLost := lost[w.RootMessageID]
				if !cwdLost {
					basis = root
				}
				e := replay.Observe(w.RecordID, w.ActorScope, w.CreatedMs, cwd, basis.ActorScope, basis.CreatedMs, basis.RecordID)
				if w.EventID == nil || (!cwdLost && !rootLost) {
					continue
				}
				row, err := q.GetEvent(ctx, *w.EventID)
				if err != nil {
					return false, err
				}
				row.ProjectKey = nil
				if e.Project != "" {
					row.ProjectKey = &e.Project
				}
				row.EventCwd, row.SessionInitialCwd, row.CwdEvidence = e.EventCWD, e.SessionInitialCWD, e.CWDEvidence
				if err := updateEventRow(ctx, q, Row(row)); err != nil {
					return false, err
				}
				obs, err := q.MiMoObservations(ctx, w.RequestKey)
				if err != nil {
					return false, err
				}
				for _, o := range obs {
					if o.SourceKey != w.SourceKey {
						continue
					}
					o.CwdMessageID, o.CwdCreatedMs, o.RootMessageID, o.RootCreatedMs = "", 0, "", 0
					if b := e.MiMoCWDSource; b != nil {
						o.CwdMessageID, o.CwdCreatedMs = b.RecordID, b.CreatedMS
					}
					if b := e.MiMoRootSource; b != nil {
						o.RootMessageID, o.RootCreatedMs = b.RecordID, b.CreatedMS
					}
					if err := q.PutMiMoObservation(ctx, sqlcgen.PutMiMoObservationParams(o)); err != nil {
						return false, err
					}
				}
				summary.Updated++
				changed = true
			}
			if len(rows) < 256 {
				break
			}
		}
	}
	return changed, nil
}
