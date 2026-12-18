package history

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
)

func validateMiMo(w EventWrite) error {
	if w.Precedence != NativeLog || w.SourceFile == "" || w.MiMoSource == "" || !nonempty(w.RecordID) || !nonempty(w.SessionID) {
		return errors.New("MiMo 请求缺少原生来源或身份")
	}
	e := model.UsageEvent{Agent: model.MiMo, RecordID: *w.RecordID, SessionID: *w.SessionID, MiMoSource: w.MiMoSource}
	scheme, id, _ := e.NativeIdentity()
	alias := EventAlias{App: model.MiMo, Scheme: scheme, Value: id}
	if w.EventKey != e.NativeSourceKey() || len(w.Aliases) != 1 || w.Aliases[0] != alias ||
		len(w.Origins) != 1 || w.Origins[0].Kind != "native_file" || w.Origins[0].Key != w.EventKey {
		return errors.New("MiMo 请求的来源证据不一致")
	}
	if w.MiMoImported && w.MiMoPending || (w.MiMoImported || w.MiMoPending) != (w.Tokens == model.TokenCounts{}) {
		return errors.New("MiMo 用量与导入标识不一致")
	}
	return nil
}

type miMoDirectoryDecision uint8

const (
	miMoUseDirectory miMoDirectoryDecision = iota
	miMoKeepDirectory
	miMoWithdrawDirectory
)

// MiMoSessionDirectory returns only the session's own directory. Never
// substitute a child agent's initial cwd or trust a path-only file key.
func (d *DB) MiMoSessionDirectory(ctx context.Context, sourceID, sessionID string) (string, error) {
	if sourceID == "" || strings.HasPrefix(sourceID, "path:") || sessionID == "" {
		return "", nil
	}
	dir, err := sqlcgen.New(d.reader).ReadMiMoSessionDirectory(ctx, sqlcgen.ReadMiMoSessionDirectoryParams{
		SourceID: sourceID, SessionID: sessionID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return dir, err
}

// MiMoDirectories only replays the accepted owner's direct observations.
// Materialize one page at a time so the visitor can stop on cancellation
// or exhaustion of the collector's staging budget.
func (d *DB) MiMoDirectories(ctx context.Context, scope string, visit func(model.MiMoDirectoryObservation) error) error {
	if scope == "" {
		return nil
	}
	q := sqlcgen.New(d.reader)
	p := sqlcgen.ReadMiMoDirectoriesParams{DirectoryScope: scope}
	for {
		rows, err := q.ReadMiMoDirectories(ctx, p)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if !nonempty(row.RecordID) || !nonempty(row.EventCwd) {
				continue
			}
			dir := model.MiMoDirectoryObservation{
				MiMoDirectorySource: model.MiMoDirectorySource{
					RecordID: *row.RecordID, CreatedMS: time.Unix(row.TsSeconds, row.TsNanos).UnixMilli(),
				},
				CWD: *row.EventCwd, Signature: row.Signature,
			}
			if err := visit(dir); err != nil {
				return err
			}
		}
		if len(rows) < 256 {
			return nil
		}
		p.AfterKey = rows[len(rows)-1].RequestKey
	}
}

// MiMoImportProofs looks up just the current page of native identities.
func (d *DB) MiMoImportProofs(ctx context.Context, requests []string) (map[string][]model.MiMoImportProof, error) {
	rows, err := sqlcgen.New(d.reader).MiMoImportsForRequests(ctx, requests)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	out := make(map[string][]model.MiMoImportProof)
	for _, r := range rows {
		out[r.RequestKey] = append(out[r.RequestKey], model.MiMoImportProof{SourceKey: r.SourceKey, Signature: r.Signature})
	}
	return out, nil
}

// MiMoObservationSignature is needed when an import ledger outlives its
// message. A missing observation cannot identify copies in other files.
func (d *DB) MiMoObservationSignature(ctx context.Context, request, source string) (string, error) {
	sig, err := sqlcgen.New(d.reader).MiMoObservationSignature(ctx, sqlcgen.MiMoObservationSignatureParams{
		RequestKey: request, SourceKey: source,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return sig, err
}

func miMoExcluded(rows []sqlcgen.MimoObservation, sourceKey, signature string) bool {
	for _, o := range rows {
		proof := model.MiMoImportProof{SourceKey: o.SourceKey, Signature: o.Signature}
		if o.State == "import" && proof.Matches(sourceKey, signature) {
			return true
		}
	}
	return false
}

// Pruning an earlier message can make a newer request fall back to a
// different project. Only allow that regression if the exact observation
// it depended on has since been confirmed as an import in the same file.
func miMoDirectory(ctx context.Context, q *sqlcgen.Queries, old sqlcgen.MimoObservation, w EventWrite) (miMoDirectoryDecision, error) {
	if old.CwdMessageID == "" || w.CWDEvidence == "direct" || miMoAtLeast(w.MiMoCWDSource, old.CwdMessageID, old.CwdCreatedMs) {
		return miMoUseDirectory, nil
	}
	return miMoLostBasis(ctx, q, w, old.CwdMessageID)
}

func miMoAtLeast(src *model.MiMoDirectorySource, id string, ms int64) bool {
	return src != nil && (src.RecordID == id || src.CreatedMS > ms || src.CreatedMS == ms && src.RecordID > id)
}

func miMoLostBasis(ctx context.Context, q *sqlcgen.Queries, w EventWrite, record string) (miMoDirectoryDecision, error) {
	ref := model.UsageEvent{Agent: model.MiMo, MiMoSource: w.MiMoSource, SessionID: *w.SessionID, RecordID: record}
	_, key, _ := ref.NativeIdentity()
	proof, err := q.MiMoObservations(ctx, key)
	if err != nil {
		return miMoKeepDirectory, err
	}
	source := ref.NativeSourceKey()
	var signature string
	for _, o := range proof {
		if o.SourceKey == source {
			signature = o.Signature
			break
		}
	}
	if miMoExcluded(proof, source, signature) {
		return miMoWithdrawDirectory, nil
	}
	return miMoKeepDirectory, nil
}

// A direct observation of a subdirectory can survive the message that
// established its root. Preserve just the root for the same cwd and owner.
// A new intervening directory, an earlier newly discovered ancestor, or
// positive import evidence permits the ordinary replay to replace it.
func preserveMiMoRoot(ctx context.Context, q *sqlcgen.Queries, old sqlcgen.MimoObservation, w *EventWrite) error {
	root := w.MiMoRootSource
	if old.RootMessageID == "" || root == nil || root.RecordID == old.RootMessageID ||
		!miMoAtLeast(&root.MiMoDirectorySource, old.RootMessageID, old.RootCreatedMs) ||
		miMoAtLeast(root.Previous, old.RootMessageID, old.RootCreatedMs) || strings.HasPrefix(w.MiMoSource, "path:") {
		return nil
	}
	decision, err := miMoLostBasis(ctx, q, *w, old.RootMessageID)
	if err != nil || decision != miMoKeepDirectory {
		return err
	}
	id, err := q.FindEventByKey(ctx, w.EventKey)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	row, err := q.GetEvent(ctx, id)
	if err != nil {
		return err
	}
	if row.ProjectKey != nil && sameText(row.EventCwd, w.EventCWD) {
		w.ProjectKey = row.ProjectKey
		w.MiMoRootSource = &model.MiMoProjectSource{MiMoDirectorySource: model.MiMoDirectorySource{RecordID: old.RootMessageID, CreatedMS: old.RootCreatedMs}}
	}
	return nil
}

func classifyMiMo(row Row, w EventWrite) (storedWriteDecision, error) {
	d := storedWriteDecision{class: Conflict, payload: w}
	if w.MiMoImported || w.MiMoPending || !sameText(row.SessionID, w.SessionID) || !sameText(row.RecordID, w.RecordID) {
		return d, nil
	}
	if _, err := row.TokensParsed(); err != nil {
		return d, err
	}
	sameOwner := row.EventKey == w.EventKey && !strings.HasPrefix(w.MiMoSource, "path:")
	if sameOwner {
		if w.ModelMissing && row.ModelMissing == 0 {
			w.ModelMissing = false
			w.ModelRaw = row.ModelRaw
			w.ModelIdentity = row.ModelIdentity
		}
		if w.miMoCWDDecision == miMoKeepDirectory || w.ProjectKey == nil && w.miMoCWDDecision != miMoWithdrawDirectory ||
			row.CwdEvidence == "direct" && w.CWDEvidence != "direct" {
			w.ProjectKey, w.EventCWD, w.SessionInitialCWD, w.CWDEvidence = row.ProjectKey, row.EventCwd, row.SessionInitialCwd, row.CwdEvidence
		}
	}
	equal := rowContentEqual(row, w) && row.CwdEvidence == w.CWDEvidence && (row.ModelMissing != 0) == w.ModelMissing
	if equal && (!sameOwner || row.SourceUpdatedMs >= w.SourceUpdatedMS) {
		d.class = Unchanged
		return d, nil
	}
	if !sameOwner || w.SourceUpdatedMS < row.SourceUpdatedMs {
		return d, nil
	}
	// Counts are mutable, even at the same timestamp. A known rollback of
	// the durable update time was rejected above.
	d.class, d.payload = Update, w
	return d, nil
}

func miMoAlias(w EventWrite) sqlcgen.FindEventByAliasParams {
	a := w.Aliases[0]
	return sqlcgen.FindEventByAliasParams{App: w.App.String(), Scheme: a.Scheme, Value: a.Value}
}

// The imported observation can withdraw its own fact or a proven mirror.
// An unrelated database with an inconsistent claim cannot revoke the winner.
func miMoImportTarget(ctx context.Context, q *sqlcgen.Queries, w EventWrite) (*Row, error) {
	a := miMoAlias(w)
	id, err := q.FindEventByAlias(ctx, a)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	stored, err := q.GetEvent(ctx, id)
	if err != nil {
		return nil, err
	}
	row := Row(stored)
	if row.App != a.App || row.OriginRank != int64(NativeLog) || !sameText(row.SessionID, w.SessionID) || !sameText(row.RecordID, w.RecordID) {
		return nil, errors.New("MiMo 导入记录身份冲突")
	}
	if row.EventKey == w.EventKey && !strings.HasPrefix(w.MiMoSource, "path:") {
		return &row, nil
	}
	if w.MiMoSignature != "" {
		observations, err := q.MiMoObservations(ctx, a.Value)
		if err != nil {
			return nil, err
		}
		for _, o := range observations {
			if o.SourceKey == row.EventKey && o.Signature == w.MiMoSignature {
				return &row, nil
			}
		}
	}
	return nil, nil
}

// planMiMoImports fills the private write batch under the collection lock.
// A ledger may outlive the original message. Restore its last verified
// projection before deciding whether a matching mirror needs a backup.
func (d *DB) planMiMoImports(ctx context.Context, ws []EventWrite) (bool, error) {
	q := sqlcgen.New(d.reader)
	needsBackup := false
	for i := range ws {
		w := &ws[i]
		if !w.MiMoImported {
			continue
		}
		if w.MiMoSignature == "" && !strings.HasPrefix(w.MiMoSource, "path:") {
			sig, err := d.MiMoObservationSignature(ctx, w.Aliases[0].Value, w.EventKey)
			if err != nil {
				return false, err
			}
			w.MiMoSignature = sig
		}
		if !needsBackup {
			row, err := miMoImportTarget(ctx, q, *w)
			if err != nil {
				return false, err
			}
			needsBackup = row != nil
		}
	}
	return needsBackup, nil
}

func excludeMiMo(ctx context.Context, q *sqlcgen.Queries, w EventWrite, backed bool, summary *WriteSummary) error {
	row, err := miMoImportTarget(ctx, q, w)
	if err != nil {
		return err
	}
	if row != nil {
		if !backed {
			return errNeedsCorrectionBackup
		}
		old, err := row.TokensParsed()
		if err != nil {
			return err
		}
		if err = q.RemoveEventOrigins(ctx, row.ID); err != nil {
			return err
		}
		if err = q.RemoveEventAliases(ctx, row.ID); err != nil {
			return err
		}
		if err = q.RemoveEvent(ctx, row.ID); err != nil {
			return err
		}
		summary.Deleted++
		summary.RemovedTokens = summary.RemovedTokens.AddCounts(old)
	}
	return q.PutMiMoObservation(ctx, sqlcgen.PutMiMoObservationParams{RequestKey: w.Aliases[0].Value, SourceKey: w.EventKey, State: "import", Signature: w.MiMoSignature})
}

func (s *WriteSummary) miMoConflict(w EventWrite) {
	if s.MiMoConflicts == nil {
		s.MiMoConflicts = map[string]uint64{}
	}
	s.MiMoConflicts[w.SourceFile]++
}

func holdMiMo(ctx context.Context, q *sqlcgen.Queries, w EventWrite, old sqlcgen.MimoObservation, summary *WriteSummary) error {
	if old.PendingCount > 0 {
		summary.MiMoRepeated++
	}
	if _, err := q.FindEventByAlias(ctx, miMoAlias(w)); err == nil {
		summary.MiMoRetained++
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	old.State = "pending"
	old.PendingCount = min(2, old.PendingCount+1)
	return q.PutMiMoObservation(ctx, sqlcgen.PutMiMoObservationParams(old))
}

// Exclusions run before native candidates, regardless of source order.
// Ancillary evidence can change without advancing the visible generation.
func writeMiMo(ctx context.Context, q *sqlcgen.Queries, ws []EventWrite, gen uint64, backed bool, summary *WriteSummary) (bool, error) {
	for _, w := range ws {
		if w.MiMoImported {
			if err := excludeMiMo(ctx, q, w, backed, summary); err != nil {
				return false, err
			}
		}
	}
	changed := false
	sessions := make(map[sqlcgen.PutMiMoSessionDirectoryParams]bool)
	for _, w := range ws {
		if w.MiMoImported {
			continue
		}
		key := w.Aliases[0].Value
		rows, err := q.MiMoObservations(ctx, key)
		if err != nil {
			return false, err
		}
		old := sqlcgen.MimoObservation{RequestKey: key, SourceKey: w.EventKey}
		for _, o := range rows {
			if o.SourceKey == w.EventKey {
				old = o
				break
			}
		}
		if miMoExcluded(rows, w.EventKey, w.MiMoSignature) {
			continue
		}
		if w.MiMoPending || old.VerifiedUsage != "" && !w.MiMoStepVerified && old.VerifiedUsage != w.MiMoUsageSignature {
			if err := holdMiMo(ctx, q, w, old, summary); err != nil {
				return false, err
			}
			continue
		}
		w.miMoCWDDecision, err = miMoDirectory(ctx, q, old, w)
		if err != nil {
			return false, err
		}
		if w.miMoCWDDecision != miMoKeepDirectory {
			if err := preserveMiMoRoot(ctx, q, old, &w); err != nil {
				return false, err
			}
		}
		before := summary.Conflicts
		wrote, err := writeEventsInTx(ctx, q, []EventWrite{w}, gen, false, summary)
		if err != nil {
			return false, err
		}
		changed = changed || wrote
		if summary.Conflicts != before {
			continue
		}
		if w.MiMoSessionDirectory != "" && !strings.HasPrefix(w.MiMoSource, "path:") {
			s := sqlcgen.PutMiMoSessionDirectoryParams{SourceID: w.MiMoSource, SessionID: *w.SessionID, Directory: w.MiMoSessionDirectory}
			if !sessions[s] {
				if err := q.PutMiMoSessionDirectory(ctx, s); err != nil {
					return false, err
				}
				sessions[s] = true
			}
		}
		next := old
		next.State = "native"
		next.Signature = w.MiMoSignature
		next.PendingCount = 0
		if w.CWDEvidence == "direct" {
			next.DirectoryScope = w.MiMoDirectoryScope
		}
		if w.miMoCWDDecision != miMoKeepDirectory {
			next.CwdMessageID, next.CwdCreatedMs = "", 0
			if basis := w.MiMoCWDSource; basis != nil {
				next.CwdMessageID, next.CwdCreatedMs = basis.RecordID, basis.CreatedMS
			}
			next.RootMessageID, next.RootCreatedMs = "", 0
			if basis := w.MiMoRootSource; basis != nil {
				next.RootMessageID, next.RootCreatedMs = basis.RecordID, basis.CreatedMS
			}
		}
		if w.MiMoStepVerified {
			next.VerifiedUsage = w.MiMoUsageSignature
		}
		if next != old {
			if err = q.PutMiMoObservation(ctx, sqlcgen.PutMiMoObservationParams(next)); err != nil {
				return false, err
			}
		}
	}
	return changed, nil
}
