package history

import (
	"context"
	"database/sql"
	"errors"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source/mimo"
)

// Group work by database and session. Only corrected or newly arrived
// observations can change a pruned request; an incomplete scan cannot.
type miMoRepairs map[sqlcgen.ReadMiMoSessionDirectoryParams]*miMoRepair
type miMoRepair struct {
	lost        map[string]sqlcgen.MimoWorkspace
	from        map[string]int64
	baseChanged bool
	live        map[string]bool
	starts      map[string]model.MiMoActorStart
}

func (r miMoRepairs) session(source, id string) *miMoRepair {
	key := sqlcgen.ReadMiMoSessionDirectoryParams{SourceID: source, SessionID: id}
	if r[key] == nil {
		r[key] = &miMoRepair{lost: make(map[string]sqlcgen.MimoWorkspace), from: make(map[string]int64), live: make(map[string]bool)}
	}
	return r[key]
}

func (r miMoRepairs) put(ctx context.Context, q *sqlcgen.Queries, w EventWrite, wrote bool) error {
	p := sqlcgen.PutMiMoWorkspaceParams{SourceKey: w.EventKey, RequestKey: w.Aliases[0].Value, SourceID: w.MiMoSource, SessionID: *w.SessionID, RecordID: *w.RecordID, ActorScope: w.MiMoDirectoryScope, CreatedMs: w.TS.UnixMilli(), UpdatedMs: w.SourceUpdatedMS}
	if w.MiMoZeroDirectory {
		p.ZeroCwd = *w.EventCWD
		p.ZeroBase = w.MiMoSessionDirectory
	}
	n, err := q.PutMiMoWorkspace(ctx, p)
	if err != nil {
		return err
	}
	change := r.session(p.SourceID, p.SessionID)
	change.live[w.EventKey] = true
	if w.MiMoDirectoryScope != "" && (w.MiMoZeroDirectory && n > 0 || w.CWDEvidence == "direct" && (wrote || n > 0)) {
		if start, ok := change.from[p.ActorScope]; !ok || p.CreatedMs < start {
			change.from[p.ActorScope] = p.CreatedMs
		}
	}
	return nil
}

func (r miMoRepairs) withdraw(ctx context.Context, q *sqlcgen.Queries, source string) error {
	w, err := q.MiMoWorkspace(ctx, source)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	r.session(w.SourceID, w.SessionID).lost[w.RecordID] = w
	return q.RemoveMiMoWorkspace(ctx, source)
}

// A child can only inherit changes before its creation, including through
// a verified chain of actors. Do not rewrite unrelated pruned requests.
func (c *miMoRepair) affected(scope string, at int64) bool {
	if c.baseChanged {
		return true
	}
	for n := 0; scope != "" && n < 64; n++ {
		if from, ok := c.from[scope]; ok && from <= at {
			return true
		}
		start, ok := c.starts[scope]
		if !ok || start.CreatedMS > at {
			break
		}
		scope, at = start.ParentScope, start.CreatedMS-1
	}
	return false
}

func (r miMoRepairs) apply(ctx context.Context, q *sqlcgen.Queries, summary *WriteSummary) (bool, error) {
	changed := false
	for key, change := range r {
		lost := change.lost
		if len(lost) == 0 && len(change.from) == 0 && !change.baseChanged {
			continue
		}
		// No second pass is necessary for a complete session, including
		// the first import. The session index also covers this count.
		if len(change.live) > 0 {
			count, err := q.CountMiMoWorkspaces(ctx, sqlcgen.CountMiMoWorkspacesParams(key))
			if err != nil {
				return false, err
			}
			if count == int64(len(change.live)) {
				continue
			}
		}
		changedBases := make(map[string]bool)
		dir, err := q.ReadMiMoSessionDirectory(ctx, key)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		replay := mimo.NewWorkspaceReplay(key.SessionID, dir, change.starts)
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
					lost[w.RecordID] = sqlcgen.MimoWorkspace{RecordID: w.RecordID, ActorScope: w.ActorScope, CreatedMs: w.CreatedMs}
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
				inherited := ""
				if w.CwdEvidence != nil && *w.CwdEvidence == "inherited" && !cwdLost {
					inherited = w.CwdMessageID
				}
				e := replay.Observe(w.RecordID, w.ActorScope, w.CreatedMs, cwd, inherited, basis.ActorScope, basis.CreatedMs, basis.RecordID)
				affected := cwdLost || rootLost || change.affected(w.ActorScope, w.CreatedMs) || changedBases[inherited]
				if affected && cwd != "" {
					changedBases[w.RecordID] = true
				}
				if w.EventID == nil || change.live[w.SourceKey] || !affected {
					continue
				}
				if !cwdLost && !rootLost && (w.ActorScope == "" || e.Project == "") {
					continue
				}
				row, err := q.GetEvent(ctx, *w.EventID)
				if err != nil {
					return false, err
				}
				before := row
				row.ProjectKey = nil
				if e.Project != "" {
					row.ProjectKey = &e.Project
				}
				row.EventCwd, row.SessionInitialCwd, row.CwdEvidence = e.EventCWD, e.SessionInitialCWD, e.CWDEvidence
				if !sameText(before.ProjectKey, row.ProjectKey) || !sameText(before.EventCwd, row.EventCwd) || !sameText(before.SessionInitialCwd, row.SessionInitialCwd) || before.CwdEvidence != row.CwdEvidence {
					if err := updateEventRow(ctx, q, Row(row)); err != nil {
						return false, err
					}
					summary.Updated++
					changed = true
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
			}
			if len(rows) < 256 {
				break
			}
		}
	}
	return changed, nil
}
