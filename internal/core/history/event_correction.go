package history

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
)

var errNeedsCorrectionBackup = errors.New("历史库纠错必须先备份")

// WriteCollected applies facts and explicit per-file retractions together.
// A read-only preflight identifies which writes may correct durable facts.
// Only one successfully completed backup authorizes those indices.
func (d *DB) WriteCollected(ctx context.Context, writes []EventWrite, retractions []EventRetraction) (WriteSummary, error) {
	return d.WriteCollectedWithRegistrations(ctx, writes, retractions, nil)
}

// WriteCollectedWithRegistrations also commits the associated source file fingerprints.
func (d *DB) WriteCollectedWithRegistrations(ctx context.Context, writes []EventWrite, retractions []EventRetraction, files []SourceFileRecord, pairs ...CodexQuotaPair) (WriteSummary, error) {
	if len(writes) == 0 && len(retractions) == 0 && len(files) == 0 {
		return WriteSummary{}, nil
	}
	_, key, err := normalizeHistoryPath(d.path)
	if err != nil {
		return WriteSummary{}, err
	}
	// Serialize correction planning, backup, and commit against other
	// collectors, not against WAL readers or latest-version opens.
	defer collectedWrites.lock(key)()
	regular := make([]EventWrite, 0, len(writes))
	var observations, dsh []EventWrite
	var agZeros, dshZeros []EventRetraction
	for _, r := range retractions {
		switch r.App {
		case model.DeepSeekHarness:
			dshZeros = append(dshZeros, r)
		case "", model.AntigravityCLI:
			agZeros = append(agZeros, r)
		default:
			return WriteSummary{}, fmt.Errorf("unsupported retraction source %q", r.App)
		}
	}
	var zcode, mimo, openCode []EventWrite
	for _, w := range writes {
		if err := validateWrite(w); err != nil {
			return WriteSummary{}, err
		}
		if w.App == model.DeepSeekHarness {
			dsh = append(dsh, w)
		} else if w.App == model.AntigravityCLI {
			observations = append(observations, w)
		} else if w.App == model.MiMo {
			mimo = append(mimo, w)
		} else if w.App == model.ZCode {
			zcode = append(zcode, w)
		} else if w.App == model.OpenCode {
			openCode = append(openCode, w)
		} else {
			regular = append(regular, w)
		}
	}
	var summary WriteSummary
	regular, allowed, claude, err := d.collectedCorrectionPlan(ctx, regular, &summary)
	if err != nil {
		return WriteSummary{}, err
	}
	var quota quotaPlan
	if len(pairs) > 0 {
		snap, err := d.ReadSnapshot(ctx)
		if err != nil {
			return WriteSummary{}, err
		}
		quota, err = planQuotaCorrections(ctx, snap.q, regular, files, pairs)
		if err = errors.Join(err, snap.Close()); err != nil {
			return WriteSummary{}, err
		}
	}
	sessionRepairs, err := d.zcodeSessionRepairs(ctx, zcode)
	if err != nil {
		return WriteSummary{}, err
	}
	upgradeMessages := len(claude.upgrades) != 0
	pending := claude.pending
	mimoBackup, err := d.planMiMoImports(ctx, mimo)
	if err != nil {
		return WriteSummary{}, err
	}
	if mimoBackup || upgradeMessages || len(allowed) != 0 || len(quota.moves) != 0 || len(sessionRepairs) != 0 || len(claude.obsolete) != 0 || len(claude.members) != 0 {
		if err := d.backupBeforeCorrection(ctx); err != nil {
			return WriteSummary{}, err
		}
	}
	conn, err := d.db.Conn(ctx)
	if err != nil {
		return WriteSummary{}, err
	}
	defer conn.Close()
	batch := trackAppend(conn)
	defer batch.stop(conn)
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return WriteSummary{}, err
	}
	defer tx.Rollback()
	q := sqlcgen.New(d.db).WithTx(tx)
	gen, err := readGeneration(ctx, q)
	if err != nil {
		return WriteSummary{}, err
	}
	ideGroupsChanged, err := writeAntigravityIDEGroups(ctx, q, files)
	if err != nil {
		return WriteSummary{}, err
	}
	var persistedMax *int64
	for _, w := range regular {
		if w.App == model.Codex && w.RecordID != nil {
			id, err := q.MaxEventID(ctx)
			if err != nil {
				return WriteSummary{}, err
			}
			persistedMax = &id
			break
		}
	}
	if upgradeMessages {
		if err := claude.upgradeMessages(ctx, q, regular, &summary); err != nil {
			return WriteSummary{}, err
		}
		// Only the canonical aliases give exact member counts and owners.
		// Reuse the regular proof checks inside the backed-up transaction.
		allowed, claude, err = planCollectedEvents(ctx, q, regular)
		if err != nil {
			return WriteSummary{}, err
		}
	}
	if len(pairs) > 0 {
		current, err := planQuotaCorrections(ctx, q, regular, files, pairs)
		if err != nil {
			return WriteSummary{}, err
		}
		if err := applyQuotaCorrections(ctx, q, quota, current, &summary); err != nil {
			return WriteSummary{}, err
		}
		files = current.completedFiles(files)
	}
	if err := claude.commit(ctx, q, regular, &summary); err != nil {
		return WriteSummary{}, err
	}
	wrote, err := writeCollectedEventsInTx(ctx, q, regular, gen, allowed, persistedMax, &summary, claude.hold)
	if err != nil {
		return WriteSummary{}, err
	}
	for _, u := range pending {
		added, err := markPendingProxy(ctx, q, u)
		if err != nil {
			return WriteSummary{}, err
		}
		wrote = wrote || added
	}
	observed, err := applyObservations(ctx, q, observations, agZeros, gen, &summary)
	if err != nil {
		return WriteSummary{}, err
	}
	dshChanged, err := applyDSHObservations(ctx, q, dsh, dshZeros, gen, &summary)
	if err != nil {
		return WriteSummary{}, err
	}
	zcodeChanged, err := writeZCodeEvents(ctx, q, zcode, gen, &summary, sessionRepairs)
	if err != nil {
		return WriteSummary{}, err
	}
	ocChanged, err := writeOpenCode(ctx, q, openCode, gen, &summary)
	if err != nil {
		return WriteSummary{}, err
	}
	if err := writeOpenCodeTotals(ctx, q, files, &summary); err != nil {
		return WriteSummary{}, err
	}
	mimoChanged, err := writeMiMo(ctx, q, mimo, gen, mimoBackup, &summary)
	if err != nil {
		return WriteSummary{}, err
	}
	for i, f := range files {
		if f.Key.App == model.MiMo && (summary.MiMoConflicts[f.Key.Path] > 0 || summary.MiMoRetained > 0 || summary.MiMoRepeated > 0) {
			files[i].Fingerprint = ""
		}
		if f.Key.App == model.OpenCode && summary.OpenCodeConflicts[f.Key.Path] > 0 {
			files[i].Fingerprint = ""
		}
		if summary.QoderConflicts[SourceFileKey{App: f.Key.App, Path: f.Key.Path}] > 0 {
			files[i].Fingerprint = ""
		}
	}
	if len(summary.retryFiles) > 0 {
		for i, rec := range files {
			key := SourceFileKey{App: rec.Key.App, Path: rec.Key.Path}
			if summary.retryFiles[key] {
				files[i].Fingerprint = ""
				delete(summary.retryFiles, key)
			}
		}
		// Cached companions have no registration in this transaction.
		for key := range summary.retryFiles {
			if key.App == model.WorkBuddy || key.App == model.WorkBuddyAI {
				if err := q.RetrySourcePath(ctx, sqlcgen.RetrySourcePathParams{App: key.App.String(), Path: key.Path}); err != nil {
					return WriteSummary{}, err
				}
			}
		}
	}
	if err := touchCollectedFilesInTx(ctx, q, files, summary.ZCodeConflicts, d.utcNow); err != nil {
		return WriteSummary{}, err
	}
	if summary.OpenCodeTotalsChanged || ocChanged || mimoChanged || wrote || observed || dshChanged || zcodeChanged || ideGroupsChanged || summary.Deleted != 0 || upgradeMessages || len(claude.members) != 0 {
		if err := bumpGeneration(ctx, q); err != nil {
			return WriteSummary{}, err
		}
		batch.generation = gen + 1
	}
	if err := tx.Commit(); err != nil {
		return WriteSummary{}, err
	}
	if batch.generation != 0 && !batch.invalid && len(batch.ids) > 0 {
		d.lastAppend.Store(batch)
	}
	return summary, nil
}

func copyProof(w EventWrite) bool {
	for _, a := range w.Aliases {
		if a.Scheme == "claude-copy" {
			return true
		}
	}
	return false
}

func (d *DB) collectedCorrectionPlan(ctx context.Context, writes []EventWrite, summary *WriteSummary) ([]EventWrite, map[int]bool, claudeForkPlan, error) {
	for _, w := range writes {
		if _, _, pair := legacyPair(w); pair || w.App == model.Codex || copyProof(w) || nativeClaude(w) || mayHaveMergedAliases(w) {
			snap, err := d.ReadSnapshot(ctx)
			if err != nil {
				return nil, nil, claudeForkPlan{}, err
			}
			upgrades, ambiguous, err := legacyClaudeMembers(ctx, snap.q, writes)
			var pending []claudeAliasUpgrade
			upgrades = slices.DeleteFunc(upgrades, func(u claudeAliasUpgrade) bool {
				if u.uncertainKey != "" {
					pending = append(pending, u)
					summary.AmbiguousClaudeProxies++
					summary.retryPosition(model.ClaudeCode, u.uncertainKey)
				}
				return u.uncertainKey != ""
			})
			if len(ambiguous) != 0 {
				kept := writes[:0]
				for i, w := range writes {
					if ambiguous[i] {
						summary.rejectClaude(w)
					} else {
						kept = append(kept, w)
					}
				}
				writes = kept
			}
			if err != nil || len(upgrades) > 0 {
				return writes, nil, claudeForkPlan{upgrades: upgrades, pending: pending}, errors.Join(err, snap.Close())
			}
			allowed, claude, err := planCollectedEvents(ctx, snap.q, writes)
			claude.pending = pending
			return writes, allowed, claude, errors.Join(err, snap.Close())
		}
	}
	return writes, nil, claudeForkPlan{}, nil
}

func planCollectedEvents(ctx context.Context, q *sqlcgen.Queries, writes []EventWrite) (map[int]bool, claudeForkPlan, error) {
	claude, err := planClaudeChanges(ctx, q, writes)
	if err != nil {
		return nil, claude, err
	}
	allowed, err := pendingCollectedCorrections(ctx, q, writes, claude.hold)
	return allowed, claude, err
}

// Plan native terminal replacements, copy merges and Codex upgrades.
// First collect all old rows that may be upgraded so a later
// count-only write in the same batch cannot accidentally inherit a strong fact.
func pendingCollectedCorrections(ctx context.Context, q *sqlcgen.Queries, writes []EventWrite, hold map[int]bool) (map[int]bool, error) {
	allowed := make(map[int]bool)
	upgraded := make(map[int64]bool)
	batch := workBuddyReadings(writes)
	for i, w := range writes {
		if hold[i] {
			continue
		}
		if conflict, err := collidedPair(ctx, q, w, batch); err != nil {
			return nil, err
		} else if conflict.owner != 0 {
			if conflict.winner != "" {
				allowed[i] = true
			}
			continue
		}
		codexStrong := w.App == model.Codex && w.RecordID != nil
		copy := copyProof(w)
		if !codexStrong && !copy && !nativeClaude(w) {
			continue
		}
		rows, byCopy, err := readHits(ctx, q, w)
		if err != nil {
			return nil, err
		}
		if copy && len(rows) > 1 {
			allowed[i] = true
		}
		if nativeClaude(w) && len(rows) == 1 && rows[0].OriginRank == int64(NativeLog) {
			d, err := selectClaudeWinner(ctx, q, rows[0], w, byCopy)
			if err != nil {
				return nil, err
			}
			if d.class == Update {
				allowed[i] = true
			}
		}
		if codexStrong {
			for _, r := range rows {
				if !sameText(r.RecordID, w.RecordID) {
					allowed[i], upgraded[r.ID] = true, true
				}
			}
		}
	}
	for i, w := range writes {
		if !weakCodex(w) || allowed[i] {
			continue
		}
		if ok, err := plansWeakTransfer(ctx, q, w, upgraded); err != nil {
			return nil, err
		} else if ok {
			allowed[i] = true
		}
	}
	return allowed, nil
}

func plansWeakTransfer(ctx context.Context, q *sqlcgen.Queries, w EventWrite, upgraded map[int64]bool) (bool, error) {
	ownerNeedsTransfer := func(id int64, err error) (bool, error) {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if upgraded[id] {
			return true, nil
		}
		r, err := q.GetEvent(ctx, id)
		return err == nil && r.App == model.Codex.String() && nonempty(r.RecordID), err
	}
	need := false
	for _, o := range w.Origins {
		ok, err := ownerNeedsTransfer(q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: o.Kind, OriginKey: o.Key}))
		if err != nil {
			return false, err
		}
		need = need || ok
	}
	for _, a := range w.Aliases {
		ok, err := ownerNeedsTransfer(q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: a.App.String(), Scheme: a.Scheme, Value: a.Value}))
		if err != nil {
			return false, err
		}
		need = need || ok
	}
	return need, nil
}

const correctionStamp = "20060102T150405Z"

func correctionPrefix(path string) string {
	return path[:len(path)-len(filepath.Ext(path))] + ".db.correction-backup-"
}

func (d *DB) backupBeforeCorrection(ctx context.Context) error {
	base := correctionPrefix(d.path) + time.Now().UTC().Format(correctionStamp)
	for attempt := 0; attempt < 100; attempt++ {
		path := base
		if attempt != 0 {
			path += "-" + strconv.Itoa(attempt)
		}
		if _, err := os.Lstat(path); err == nil {
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err := sqliteengine.VacuumInto(ctx, d.db, path); err != nil {
			return fmt.Errorf("历史库纠错前备份失败（%s）：%w", path, err)
		}
		return nil
	}
	return errors.New("历史库纠错前备份失败：同秒备份文件名已用尽")
}

func hasOverlap(ctx context.Context, q *sqlcgen.Queries, w EventWrite) (bool, error) {
	ts := w.TS.Unix()
	low, high := int64(math.MinInt64), int64(math.MaxInt64)
	if ts >= math.MinInt64+600 {
		low = ts - 600
	}
	if ts <= math.MaxInt64-600 {
		high = ts + 600
	}
	p := eventParams(0, w, ParserRevision)
	_, err := q.FindOverlap(ctx, sqlcgen.FindOverlapParams{App: p.App, ModelIdentity: p.ModelIdentity, InputTokens: p.InputTokens,
		OutputTokens: p.OutputTokens, CacheWriteTokens: p.CacheWriteTokens, CacheReadTokens: p.CacheReadTokens,
		MinSecond: low, MaxSecond: high})
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func writeEventsInTx(ctx context.Context, q *sqlcgen.Queries, writes []EventWrite, gen uint64, allowCorrection bool, summary *WriteSummary) (bool, error) {
	return writeEventsWithProof(ctx, q, writes, gen, allowCorrection, nil, summary)
}

func writeEventsWithProof(ctx context.Context, q *sqlcgen.Queries, writes []EventWrite, gen uint64,
	allowCorrection bool, persistedMax *int64, summary *WriteSummary) (bool, error) {
	var changed bool
	for _, w := range writes {
		if err := validateWrite(w); err != nil {
			return false, err
		}
		evidence := withClaudeOrigins(withCodeBuddyEvidence(w))
		rows, byCopy, err := readHits(ctx, q, evidence)
		if err != nil {
			return false, err
		}
		if persistedMax != nil && !allowCorrection && w.App == model.Codex && w.RecordID != nil {
			for _, r := range rows {
				// A concurrent writer might have changed hits after the
				// snapshot. Never upgrade an unbacked durable row. Rows
				// added inside this transaction do not represent old facts.
				if r.ID <= *persistedMax && !sameText(r.RecordID, w.RecordID) {
					return false, fmt.Errorf("%w: Codex event %d", errNeedsCorrectionBackup, r.ID)
				}
			}
		}
		mirror := codexMirror(w)
		var foreign []int64
		if mirror != nil {
			group := rows[:0]
			for _, row := range rows {
				if nonempty(row.RecordID) && !sameText(row.RecordID, w.RecordID) {
					foreign = append(foreign, row.ID)
				} else {
					group = append(group, row)
				}
			}
			rows = group
		}
		if len(rows) > 1 || len(foreign) > 0 {
			proven := mirror != nil || copyProof(w)
			if !proven {
				return false, errors.New("身份冲突：没有合并不同事件的同一请求证据")
			}
			if !allowCorrection {
				return false, errNeedsCorrectionBackup
			}
		}
		var id int64
		if len(rows) == 0 {
			if len(w.Aliases) == 0 {
				ok, err := hasOverlap(ctx, q, w)
				if err != nil {
					return false, err
				}
				if ok {
					summary.OverlapCandidates++
				}
			}
			payload := bestCodeBuddyObservation(w)
			id, err = insertEvent(ctx, q, payload)
			if err != nil {
				return false, err
			}
			if w.App == model.ZCode && w.SessionID == nil {
				if err := q.UpsertMeta(ctx, sqlcgen.UpsertMetaParams{Key: zcodeNullSessionKey(id), Value: w.EventKey}); err != nil {
					return false, err
				}
			}
			if nativeClaude(w) && len(evidence.Origins) > len(w.Origins) {
				if err := saveClaudeWinner(ctx, q, id, w.EventKey); err != nil {
					return false, err
				}
			}
			summary.report(w.EventKey, Insert)
			summary.Inserted++
			summary.InsertedTokens = summary.InsertedTokens.AddCounts(payload.Tokens)
			changed = true
		} else {
			if len(rows) > 1 {
				if err := chooseKeeper(rows); err != nil {
					return false, err
				}
				if nativeClaude(w) {
					ok, err := mayMergeClaude(ctx, q, rows, w)
					if err != nil {
						return false, err
					}
					if !ok {
						summary.rejectClaude(w)
						continue
					}
				}
			}
			old := rows[0]
			id = old.ID
			decision, err := classifyStoredRow(ctx, q, old, w, byCopy && len(rows) == 1 || nativeClaude(w) && len(rows) > 1)
			if err != nil {
				return false, err
			}
			if decision.unprovenNative {
				summary.rejectNative(w)
				continue
			}
			if decision.unprovenClaude || (nativeClaude(w) && decision.class == Stale && copyProof(w) && len(w.Origins) > 1) {
				summary.rejectClaude(w)
				continue
			}
			if w.App == model.AntigravityIDE && decision.class == Conflict {
				return false, errors.New(model.AntigravityIDEName + " 响应身份冲突")
			}
			if err := rememberIncomingProxy(ctx, q, old, w); err != nil {
				return false, err
			}
			if len(rows) > 1 {
				if err := mergeFacts(ctx, q, rows[0].ID, rows[1:]); err != nil {
					return false, err
				}
				summary.Merged += uint64(len(rows) - 1)
				changed = true
			}
			switch summary.report(w.EventKey, decision.class) {
			case Update:
				summary.Updated++
			case Unchanged:
				summary.Unchanged++
			case Conflict:
				summary.Conflicts++
			case Stale:
				summary.Stale++
			}
			switch decision.class {
			case Update:
				payload := decision.payload
				if nativeClaude(w) && old.OriginRank == int64(CcsImport) {
					if err := rememberProxy(ctx, q, old); err != nil {
						return false, err
					}
				}
				if nativeClaude(w) && old.OriginRank == int64(NativeLog) && !decision.settingsOnly && !allowCorrection {
					return false, errNeedsCorrectionBackup
				}
				if w.App == model.ZCode && old.SessionID == nil && payload.SessionID != nil && !allowCorrection {
					return false, errNeedsCorrectionBackup
				}
				if w.App == model.ZCode && old.ProjectKey != nil {
					// The session's current directory can move between scans.
					payload.ProjectKey = old.ProjectKey
				}
				if !(w.App == model.Codex && old.RecordID == nil && w.RecordID != nil) {
					payload.EventKey = old.EventKey
				}
				if decision.settingsOnly {
					err = setRequestSettings(ctx, q, id, payload)
				} else if w.App == model.AntigravityIDE {
					// A copy can identify the model without owning the original session or project.
					old.ModelRaw, old.ModelIdentity, old.ModelMissing = payload.ModelRaw, payload.ModelIdentity, 0
					old.IdentityRevision = IdentityRevision
					err = updateEventRow(ctx, q, old)
				} else {
					err = updateEvent(ctx, q, id, payload, ParserRevision)
				}
				if err != nil {
					return false, err
				}
				if nativeCodeBuddy(w) && decision.meta == nil {
					// First native observation of a non-native historical row.
					decision.meta = &codeBuddyMetaUpdate{after: decision.payload.EventKey}
				}
				changed = true
			case Conflict:
				if w.App == model.OpenCode {
					summary.openCodeConflict(w.SourceFile, *w.SessionID)
					continue
				}
				if w.App == model.MiMo {
					summary.miMoConflict(w)
					continue
				}
				if w.App == model.ZCode {
					if summary.ZCodeConflicts == nil {
						summary.ZCodeConflicts = make(map[string]uint64)
					}
					summary.ZCodeConflicts[w.SourceFile]++
					if decision.legacySession {
						if summary.ZCodeLegacySessions == nil {
							summary.ZCodeLegacySessions = make(map[string]uint64)
						}
						summary.ZCodeLegacySessions[w.SourceFile]++
					}
					continue
				}
				if isQoderApp(w.App) {
					if summary.QoderConflicts == nil {
						summary.QoderConflicts = make(map[SourceFileKey]uint64)
					}
					summary.QoderConflicts[SourceFileKey{App: w.App, Path: w.SourceFile}]++
					continue
				}
			case Stale:
				if nativeClaude(w) && copyProof(w) {
					evidence.Aliases = slices.DeleteFunc(slices.Clone(evidence.Aliases), func(a EventAlias) bool { return a.Scheme == "claude-copy" })
				}
			}
			if decision.nativeWinner != "" {
				if err := q.UpsertMeta(ctx, sqlcgen.UpsertMetaParams{Key: nativeWinnerKey(id), Value: decision.nativeWinner}); err != nil {
					return false, err
				}
			}
			if decision.meta != nil {
				if err := saveCodeBuddyWinner(ctx, q, id, old.EventKey, *decision.meta); err != nil {
					return false, err
				}
			}
			if decision.claudeWinner != "" && (decision.claudeWinner != old.EventKey || w.EventKey != old.EventKey || len(evidence.Origins) > len(w.Origins)) {
				if err := saveClaudeWinner(ctx, q, id, decision.claudeWinner); err != nil {
					return false, err
				}
			}
		}
		for _, f := range foreign {
			if err := q.TransferOrigin(ctx, sqlcgen.TransferOriginParams{Keeper: id, Kind: mirror.Kind, OriginKey: mirror.Key, PreviousOwner: f}); err != nil {
				return false, err
			}
			changed = true
		}
		for _, a := range evidence.Aliases {
			p := sqlcgen.FindEventByAliasParams{App: a.App.String(), Scheme: a.Scheme, Value: a.Value}
			owner, err := q.FindEventByAlias(ctx, p)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				if next, old, ok := legacyPair(w); ok && next == a {
					n, err := q.ReplacePairAlias(ctx, sqlcgen.ReplacePairAliasParams{EventID: id, App: p.App, Scheme: p.Scheme, OldValue: old, NewValue: p.Value})
					if err != nil {
						return false, err
					}
					if n != 0 {
						changed = true
						continue
					}
				}
				n, err := q.AddAlias(ctx, sqlcgen.AddAliasParams{EventID: id, App: p.App, Scheme: p.Scheme, Value: p.Value, CreatedGeneration: int64(gen)})
				if err != nil {
					return false, err
				}
				summary.AliasesAdded += uint64(n)
				changed = changed || n != 0
			case err != nil:
				return false, err
			case owner != id:
				if err := canTransferPosition(ctx, q, owner, w, allowCorrection); err != nil {
					return false, err
				}
				if err := q.TransferAlias(ctx, sqlcgen.TransferAliasParams{Keeper: id, App: p.App, Scheme: p.Scheme, Value: p.Value, PreviousOwner: owner}); err != nil {
					return false, err
				}
				summary.AliasesAdded++
				changed = true
			}
		}
		for _, o := range evidence.Origins {
			if mirror != nil && o.Kind == mirror.Kind && o.Key == mirror.Key {
				continue
			}
			p := sqlcgen.FindEventByOriginParams{Kind: o.Kind, OriginKey: o.Key}
			owner, err := q.FindEventByOrigin(ctx, p)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				n, err := addOrigin(ctx, q, id, o)
				if err != nil {
					return false, err
				}
				summary.OriginsAdded += uint64(n)
				changed = changed || n != 0
			case err != nil:
				return false, err
			case owner != id:
				if err := canTransferPosition(ctx, q, owner, w, allowCorrection); err != nil {
					return false, err
				}
				if err := q.TransferOrigin(ctx, sqlcgen.TransferOriginParams{Keeper: id, Kind: p.Kind, OriginKey: p.OriginKey, PreviousOwner: owner}); err != nil {
					return false, err
				}
				summary.OriginsAdded++
				changed = true
			}
		}
		attested, err := rememberDeclaredProxy(ctx, q, id, w)
		if err != nil {
			return false, err
		}
		changed = changed || attested
	}
	return changed, nil
}

func canTransferPosition(ctx context.Context, q *sqlcgen.Queries, owner int64, w EventWrite, allowCorrection bool) error {
	if !weakCodex(w) {
		return fmt.Errorf("事件身份已绑定其他事实 %d", owner)
	}
	row, err := q.GetEvent(ctx, owner)
	if err != nil {
		return err
	}
	if writeAllowed(Row(row), w) {
		return fmt.Errorf("事件身份已绑定其他事实 %d", owner)
	}
	if !allowCorrection {
		return errNeedsCorrectionBackup
	}
	return nil
}

func chooseKeeper(rows []Row) error {
	totals := make(map[int64]model.TokenCounts, len(rows))
	for _, row := range rows {
		t, err := row.TokensParsed()
		if err != nil {
			return err
		}
		totals[row.ID] = t
	}
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.OriginRank != b.OriginRank {
			return a.OriginRank > b.OriginRank
		}
		if a.TsSeconds != b.TsSeconds {
			return a.TsSeconds > b.TsSeconds
		}
		if a.TsNanos != b.TsNanos {
			return a.TsNanos > b.TsNanos
		}
		if n := totals[a.ID].Total().Cmp(totals[b.ID].Total()); n != 0 {
			return n > 0
		}
		if nonempty(a.SessionID) != nonempty(b.SessionID) {
			return nonempty(a.SessionID)
		}
		if nonempty(a.SessionID) && *a.SessionID != *b.SessionID {
			return *a.SessionID < *b.SessionID
		}
		if a.EventKey != b.EventKey {
			return a.EventKey < b.EventKey
		}
		return a.ID < b.ID
	})
	return nil
}

func mergeFacts(ctx context.Context, q *sqlcgen.Queries, keeper int64, losers []Row) error {
	if err := preserveHighWater(ctx, q); err != nil {
		return err
	}
	for _, r := range losers {
		if err := q.RetargetEventAliases(ctx, sqlcgen.RetargetEventAliasesParams{Keeper: keeper, Loser: r.ID}); err != nil {
			return err
		}
		if err := q.RetargetEventOrigins(ctx, sqlcgen.RetargetEventOriginsParams{Keeper: keeper, Loser: r.ID}); err != nil {
			return err
		}
		if r.App == model.Codex.String() {
			if err := q.DeleteMeta(ctx, nativeWinnerKey(r.ID)); err != nil {
				return err
			}
		}
		if r.App == model.ClaudeCode.String() {
			if err := q.DeleteMeta(ctx, proxyProofKey(r.ID)); err != nil {
				return err
			}
			if err := q.DeleteMeta(ctx, claudeWinnerKey(r.ID)); err != nil {
				return err
			}
		}
		if err := q.RemoveEvent(ctx, r.ID); err != nil {
			return err
		}
	}
	return nil
}
