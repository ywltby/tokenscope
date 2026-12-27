package history

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
)

// SourceFileKey identifies one file within one source and root context.
type SourceFileKey struct {
	App        model.AgentKind
	Root, Path string
}

// SourceCollectStats contains the collector diagnostics persisted per file.
type SourceCollectStats struct {
	LinesSeen, BadLines, SkippedSidechain, SkippedSynthetic uint64
	SkippedZeroUsage, SkippedNoModel                        uint64
	IgnoredTokenUsageRecord, Events                         uint64
}

// SourceFileRecord is a successful observation or fingerprint-only cache hit.
// A missing LastSuccessUTC preserves the previous successful parse timestamp.
type SourceFileRecord struct {
	Key             SourceFileKey
	Fingerprint     string
	SizeBytes       uint64
	MTimeMS         int64
	ContextRevision string
	LastSuccessUTC  *string
	Stats           SourceCollectStats
	Diagnostic      *string
	// AntigravityIDEGroups is transient registration evidence. It is written
	// to dedicated history tables in the same transaction as the file record.
	AntigravityIDEGroups []model.AntigravityIDEGroup
	OpenCodeCounters     []model.OpenCodeCounter
}

// StoredSourceFile is a source registration. Its state never deletes events.
type StoredSourceFile struct {
	SourceFileRecord
	State        string
	LastSeenUTC  *string
	Observations uint64
}

func (d *DB) SourceFile(ctx context.Context, key SourceFileKey) (StoredSourceFile, error) {
	if _, err := model.ParseAgentKind(key.App.String()); err != nil {
		return StoredSourceFile{}, err
	}
	row, err := sqlcgen.New(d.reader).ReadSourceFile(ctx, sqlcgen.ReadSourceFileParams{
		App: key.App.String(), Root: key.Root, Path: key.Path,
	})
	if err != nil {
		return StoredSourceFile{}, err
	}
	return storedSourceFile(row)
}

// SourceFiles lists registrations in stable app/root/path order in one frozen
// transaction. SQL loads at most one bounded keyset page at a time.
func (d *DB) SourceFiles(ctx context.Context) (result []StoredSourceFile, err error) {
	tx, err := sqliteengine.BeginFrozenReadTx(ctx, d.reader)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := tx.Rollback(); closeErr != nil && !errors.Is(closeErr, sql.ErrTxDone) {
			err = errors.Join(err, closeErr)
		}
	}()
	q := sqlcgen.New(d.reader).WithTx(tx)
	params := sqlcgen.ScanSourceFilesPageParams{BatchSize: MaxScanBatch}
	for {
		rows, err := q.ScanSourceFilesPage(ctx, params)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			stored, err := storedSourceFile(row)
			if err != nil {
				return nil, err
			}
			result = append(result, stored)
		}
		if len(rows) < MaxScanBatch {
			return result, nil
		}
		last := rows[len(rows)-1]
		params.AfterApp, params.AfterRoot, params.AfterPath = &last.App, last.Root, last.Path
	}
}

func storedSourceFile(row sqlcgen.SourceFile) (StoredSourceFile, error) {
	app, err := model.ParseAgentKind(row.App)
	if err != nil {
		return StoredSourceFile{}, err
	}
	return StoredSourceFile{
		SourceFileRecord: SourceFileRecord{
			Key:         SourceFileKey{App: app, Root: row.Root, Path: row.Path},
			Fingerprint: row.Fingerprint, SizeBytes: uint64(max(0, row.SizeBytes)),
			MTimeMS: row.MtimeMs, ContextRevision: row.ContextRevision, LastSuccessUTC: row.LastSuccessUtc, Diagnostic: row.Diagnostic,
			Stats: SourceCollectStats{
				LinesSeen: uint64(max(0, row.LinesSeen)), BadLines: uint64(max(0, row.BadLines)),
				SkippedSidechain: uint64(max(0, row.SkippedSidechain)), SkippedSynthetic: uint64(max(0, row.SkippedSynthetic)),
				SkippedZeroUsage: uint64(max(0, row.SkippedZeroUsage)), SkippedNoModel: uint64(max(0, row.SkippedNoModel)),
				IgnoredTokenUsageRecord: uint64(max(0, row.IgnoredTokenUsageRecord)), Events: uint64(max(0, row.ParsedEvents)),
			},
		},
		State: row.State, LastSeenUTC: row.LastSeenUtc, Observations: uint64(max(0, row.Observations)),
	}, nil
}

func (d *DB) SourceFileCount(ctx context.Context) (uint64, error) {
	n, err := sqlcgen.New(d.reader).CountSourceFiles(ctx)
	return uint64(max(0, n)), err
}

func (d *DB) TouchSourceFile(ctx context.Context, rec SourceFileRecord) error {
	return touchSourceFile(ctx, sqlcgen.New(d.db), rec, d.utcNow())
}

func touchSourceFile(ctx context.Context, q *sqlcgen.Queries, rec SourceFileRecord, now string) error {
	if _, err := model.ParseAgentKind(rec.Key.App.String()); err != nil {
		return err
	}
	return q.UpsertSourceFile(ctx, sqlcgen.UpsertSourceFileParams{
		App: rec.Key.App.String(), Root: rec.Key.Root, Path: rec.Key.Path,
		Fingerprint: rec.Fingerprint, SizeBytes: int64(rec.SizeBytes), MtimeMs: rec.MTimeMS,
		ContextRevision: rec.ContextRevision, LastSeenUtc: &now, LastSuccessUtc: rec.LastSuccessUTC, Diagnostic: rec.Diagnostic,
		LinesSeen: int64(rec.Stats.LinesSeen), BadLines: int64(rec.Stats.BadLines),
		SkippedSidechain: int64(rec.Stats.SkippedSidechain), SkippedSynthetic: int64(rec.Stats.SkippedSynthetic),
		SkippedZeroUsage: int64(rec.Stats.SkippedZeroUsage), SkippedNoModel: int64(rec.Stats.SkippedNoModel),
		IgnoredTokenUsageRecord: int64(rec.Stats.IgnoredTokenUsageRecord), ParsedEvents: int64(rec.Stats.Events),
	})
}

// touchCollectedFilesInTx uses the same transaction as usage events and
// retractions. Antigravity's physical file may be observed through more than
// one context. A stable new observation invalidates another root's cache
// only when the captured byte fingerprint or context no longer matches.
func touchCollectedFilesInTx(ctx context.Context, q *sqlcgen.Queries, registrations []SourceFileRecord, zcodeConflicts map[string]uint64, clock func() string) error {
	const app = model.AntigravityCLI
	roots := make(map[string]struct{})
	for _, rec := range registrations {
		if rec.Key.App == app {
			roots[rec.Key.Root] = struct{}{}
		}
	}
	if len(roots) != 0 {
		params := sqlcgen.ScanSourceRootsPageParams{App: app.String(), BatchSize: MaxScanBatch}
		for {
			found, err := q.ScanSourceRootsPage(ctx, params)
			if err != nil {
				return err
			}
			for _, root := range found {
				roots[root] = struct{}{}
			}
			if len(found) < MaxScanBatch {
				break
			}
			last := found[len(found)-1]
			params.AfterRoot = &last
		}
	}
	ordered := make([]string, 0, len(roots))
	for root := range roots {
		ordered = append(ordered, root)
	}
	slices.Sort(ordered)
	for _, rec := range registrations {
		if rec.Key.App == model.ZCode && zcodeConflicts[rec.Key.Path] != 0 {
			rec.Fingerprint = ""
		}
		if err := touchSourceFile(ctx, q, rec, clock()); err != nil {
			return err
		}
		if rec.Key.App != app {
			continue
		}
		for _, other := range ordered {
			if other == rec.Key.Root {
				continue
			}
			err := q.InvalidateSourceContext(ctx, sqlcgen.InvalidateSourceContextParams{
				App: app.String(), Root: other, Path: rec.Key.Path,
				Fingerprint: rec.Fingerprint, ContextRevision: rec.ContextRevision,
			})
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// MarkSourcesMissing updates source registration state without touching usage.
func (d *DB) MarkSourcesMissing(ctx context.Context, keys []SourceFileKey) (uint64, error) {
	q := sqlcgen.New(d.db)
	now := d.utcNow()
	var changed uint64
	for _, key := range keys {
		if _, err := model.ParseAgentKind(key.App.String()); err != nil {
			return changed, err
		}
		n, err := q.SetSourceFileMissing(ctx, sqlcgen.SetSourceFileMissingParams{
			App: key.App.String(), Root: key.Root, Path: key.Path, LastSeenUtc: &now,
		})
		if err != nil {
			return changed, err
		}
		changed += uint64(n)
	}
	return changed, nil
}

func (d *DB) MarkSourceUnreadable(ctx context.Context, key SourceFileKey, diagnostic string) (bool, error) {
	if _, err := model.ParseAgentKind(key.App.String()); err != nil {
		return false, err
	}
	n, err := sqlcgen.New(d.db).SetSourceFileUnreadable(ctx, sqlcgen.SetSourceFileUnreadableParams{
		App: key.App.String(), Root: key.Root, Path: key.Path, Diagnostic: &diagnostic,
	})
	return n > 0, err
}

// ResetFingerprints clears source registrations only. Historical events,
// aliases, origins and day rollups survive a rescan.
func (d *DB) ResetFingerprints(ctx context.Context) (uint64, error) {
	n, err := sqlcgen.New(d.db).DeleteSourceFingerprints(ctx)
	return uint64(max(0, n)), err
}
