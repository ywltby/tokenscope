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
	"sort"
	"strconv"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
)

var errNeedsCorrectionBackup = errors.New("历史库纠错必须先备份")

// WriteCollected applies facts and explicit Antigravity retractions together.
// A transaction that detects a correction rolls back in full before a VACUUM
// backup. Only a successful backup authorizes the second transaction to merge.
func (d *DB) WriteCollected(ctx context.Context, writes []EventWrite, retractions []EventRetraction) (WriteSummary, error) {
	return d.WriteCollectedWithRegistrations(ctx, writes, retractions, nil)
}

// WriteCollectedWithRegistrations also commits the associated source file fingerprints.
func (d *DB) WriteCollectedWithRegistrations(ctx context.Context, writes []EventWrite, retractions []EventRetraction, files []SourceFileRecord) (WriteSummary, error) {
	if len(writes) == 0 && len(retractions) == 0 && len(files) == 0 {
		return WriteSummary{}, nil
	}
	_, key, err := normalizeHistoryPath(d.path)
	if err != nil {
		return WriteSummary{}, err
	}
	// Serialize correction planning, backup, and retry against other
	// collectors, not against WAL readers or latest-version opens.
	defer collectedWrites.lock(key)()
	regular := make([]EventWrite, 0, len(writes))
	var observations []EventWrite
	for _, w := range writes {
		if err := validateWrite(w); err != nil {
			return WriteSummary{}, err
		}
		if w.App == model.AntigravityCLI {
			observations = append(observations, w)
		} else {
			regular = append(regular, w)
		}
	}
	apply := func(allowCorrection bool) (WriteSummary, error) {
		tx, err := d.db.BeginTx(ctx, nil)
		if err != nil {
			return WriteSummary{}, err
		}
		defer tx.Rollback()
		q := sqlcgen.New(d.db).WithTx(tx)
		gen, err := readGeneration(ctx, q)
		if err != nil {
			return WriteSummary{}, err
		}
		var summary WriteSummary
		wrote, err := writeCollectedEventsInTx(ctx, q, regular, gen, allowCorrection, &summary)
		if err != nil {
			return WriteSummary{}, err
		}
		observed, err := applyObservations(ctx, q, observations, retractions, gen, &summary)
		if err != nil {
			return WriteSummary{}, err
		}
		if err := touchCollectedFilesInTx(ctx, q, files); err != nil {
			return WriteSummary{}, err
		}
		if wrote || observed {
			if err := bumpGeneration(ctx, q); err != nil {
				return WriteSummary{}, err
			}
		}
		if err := tx.Commit(); err != nil {
			return WriteSummary{}, err
		}
		return summary, nil
	}
	out, err := apply(false)
	if !errors.Is(err, errNeedsCorrectionBackup) {
		return out, err
	}
	if err := d.backupBeforeCorrection(ctx); err != nil {
		return WriteSummary{}, err
	}
	return apply(true)
}

func (d *DB) backupBeforeCorrection(ctx context.Context) error {
	stamp := time.Now().UTC().Format("20060102T150405Z")
	base := d.path[:len(d.path)-len(filepath.Ext(d.path))] + ".db.correction-backup-" + stamp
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
	var changed bool
	for _, w := range writes {
		if err := validateWrite(w); err != nil {
			return false, err
		}
		rows, byCopy, err := readHits(ctx, q, w)
		if err != nil {
			return false, err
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
			proven := mirror != nil
			for _, a := range w.Aliases {
				proven = proven || a.Scheme == "claude-copy"
			}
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
			id, err = insertEvent(ctx, q, w)
			if err != nil {
				return false, err
			}
			summary.Inserted++
			summary.InsertedTokens = summary.InsertedTokens.AddCounts(w.Tokens)
			changed = true
		} else {
			if len(rows) > 1 {
				if err := chooseKeeper(rows); err != nil {
					return false, err
				}
				if err := mergeFacts(ctx, q, rows[0].ID, rows[1:]); err != nil {
					return false, err
				}
				summary.Merged += uint64(len(rows) - 1)
				changed = true
			}
			old := rows[0]
			id = old.ID
			class, err := classifyRow(old, w, byCopy && len(rows) == 1)
			if err != nil {
				return false, err
			}
			switch class {
			case Update:
				payload := w
				if !(w.App == model.Codex && old.RecordID == nil && w.RecordID != nil) {
					payload.EventKey = old.EventKey
				}
				if err := updateEvent(ctx, q, id, payload, ParserRevision); err != nil {
					return false, err
				}
				summary.Updated++
				changed = true
			case Unchanged:
				summary.Unchanged++
			case Conflict:
				summary.Conflicts++
			case Stale:
				summary.Stale++
			}
		}
		for _, f := range foreign {
			if err := q.TransferOrigin(ctx, sqlcgen.TransferOriginParams{Keeper: id, Kind: mirror.Kind, OriginKey: mirror.Key, PreviousOwner: f}); err != nil {
				return false, err
			}
			changed = true
		}
		for _, a := range w.Aliases {
			p := sqlcgen.FindEventByAliasParams{App: a.App.String(), Scheme: a.Scheme, Value: a.Value}
			owner, err := q.FindEventByAlias(ctx, p)
			switch {
			case errors.Is(err, sql.ErrNoRows):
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
		for _, o := range w.Origins {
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
		if err := q.RemoveEvent(ctx, r.ID); err != nil {
			return err
		}
	}
	return nil
}
