package history

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
)

// CodexQuotaPair comes only from the live pairing window of a stable file.
// Count reproduces the observation emitted by the original v7 parser.
type CodexQuotaPair struct {
	Record, Count EventWrite
	File          SourceFileKey
}

type quotaPlan struct {
	// A single v7 weak fact may own count origins for several responses.
	moves      map[int64]map[string]int64
	unresolved map[SourceFileKey]bool
	ambiguous  uint64
}

const CodexQuotaDiagnostic = "codex_quota_ambiguous"

// CodexContentStamp returns the size/time prefix only when the checkpoint
// also carries a complete SHA-256. Ordinary cache hits can compare the
// prefix. A destructive correction must compare the entire fingerprint.
func (file SourceFileRecord) CodexContentStamp() string {
	fp := file.Fingerprint
	i := strings.LastIndexByte(fp, ':')
	if file.Key.App != model.Codex || i <= 0 || len(fp)-i-1 != 2*sha256.Size {
		return ""
	}
	stamp, digest := fp[:i], fp[i+1:]
	var sum [sha256.Size]byte
	if _, err := hex.Decode(sum[:], []byte(digest)); err != nil || !strings.Contains(stamp, ":") {
		return ""
	}
	return stamp
}

// Advance the parser revision even when evidence is missing. A replay may
// itself add the missing origin, which would not prove historical ownership.
// Keep the warning on cache hits without having to reparse every file.
func (p quotaPlan) completedFiles(files []SourceFileRecord) []SourceFileRecord {
	if len(p.unresolved) == 0 {
		return files
	}
	files = slices.Clone(files)
	diagnostic := CodexQuotaDiagnostic
	for i := range files {
		if p.unresolved[files[i].Key] {
			files[i].Diagnostic = &diagnostic
		}
	}
	return files
}

func planQuotaCorrections(ctx context.Context, q *sqlcgen.Queries, writes []EventWrite, files []SourceFileRecord, pairs []CodexQuotaPair) (quotaPlan, error) {
	plan := quotaPlan{moves: make(map[int64]map[string]int64), unresolved: make(map[SourceFileKey]bool)}
	independent := make(map[EventAlias]bool)
	for _, w := range writes {
		if weakCodex(w) {
			for _, a := range w.Aliases {
				independent[a] = true
			}
		}
	}
	stable := make(map[SourceFileKey]string)
	for _, file := range files {
		if file.CodexContentStamp() != "" && file.Diagnostic == nil {
			stable[file.Key] = file.Fingerprint
		}
	}
	// Locate by actual count origin. A replay alias alone also describes
	// unrelated weak calls and must never nominate a row for deletion.
	groups := make(map[int64][]CodexQuotaPair)
	for _, pair := range pairs {
		id, err := q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: "native_file", OriginKey: pair.Count.EventKey})
		if errors.Is(err, sql.ErrNoRows) {
			id, err = q.FindEventByKey(ctx, pair.Count.EventKey)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
		}
		if err != nil {
			return plan, err
		}
		groups[id] = append(groups[id], pair)
	}
	for id, group := range groups {
		row, err := q.GetEvent(ctx, id)
		if err != nil {
			return plan, err
		}
		// A previously transferred count is now owned by a response.
		if row.RecordID != nil {
			continue
		}
		moves, err := proveQuotaOrigins(ctx, q, Row(row), group, independent, stable)
		if err != nil {
			return plan, err
		}
		if moves == nil {
			plan.ambiguous++
			for _, pair := range group {
				plan.unresolved[pair.File] = true
			}
			continue
		}
		plan.moves[id] = moves
	}
	return plan, nil
}

func proveQuotaOrigins(ctx context.Context, q *sqlcgen.Queries, weak Row, group []CodexQuotaPair, independent map[EventAlias]bool, stable map[SourceFileKey]string) (map[string]int64, error) {
	if weak.App != model.Codex.String() || weak.OriginRank != int64(NativeLog) || weak.ParserRevision != ParserRevision {
		return nil, nil
	}
	proofs, err := q.CountCodexProofs(ctx, weak.ID)
	if err != nil {
		return nil, err
	}
	if proofs.Aliases != 1 || proofs.ForeignOrigins != 0 {
		return nil, nil
	}
	moves := make(map[string]int64)
	matched := false
	for _, pair := range group {
		count, record := pair.Count, pair.Record
		if !weakCodex(count) || record.App != model.Codex || !nonempty(record.RecordID) ||
			count.Precedence != NativeLog || record.Precedence != NativeLog || count.Tokens != record.Tokens ||
			len(count.Aliases) != 1 || count.Aliases[0].Scheme != "codex-usage" || independent[count.Aliases[0]] ||
			len(record.Aliases) != 1 || record.Aliases[0].Scheme != "codex-response" || stable[pair.File] == "" {
			return nil, nil
		}
		// Replacing a turn boundary with a notice at the same line must not
		// retroactively erase an independent call from different source bytes.
		previous, err := q.ReadSourceFile(ctx, sqlcgen.ReadSourceFileParams{App: pair.File.App.String(), Root: pair.File.Root, Path: pair.File.Path})
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if previous.ContextRevision != "7|" || previous.State != "present" || previous.Diagnostic != nil ||
			previous.Fingerprint != stable[pair.File] {
			return nil, nil
		}
		for _, w := range []EventWrite{count, record} {
			if !strings.HasPrefix(strings.ToLower(w.EventKey), "native|codex|"+pair.File.Path+"|") {
				return nil, nil
			}
			a := w.Aliases[0]
			alias, err := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: model.Codex.String(), Scheme: a.Scheme, Value: a.Value})
			if errors.Is(err, sql.ErrNoRows) {
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			owner, err := q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: "native_file", OriginKey: w.EventKey})
			if errors.Is(err, sql.ErrNoRows) {
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			if alias != owner {
				return nil, nil
			}
			if weakCodex(w) {
				if owner != weak.ID {
					return nil, nil
				}
				if w.EventKey == weak.EventKey && rowContentEqual(weak, w) {
					matched = true
				}
				continue
			}
			strong, err := q.GetEvent(ctx, owner)
			if err != nil {
				return nil, err
			}
			if strong.OriginRank != int64(NativeLog) || !rowContentEqual(Row(strong), record) {
				return nil, nil
			}
			if dst, ok := moves[count.EventKey]; ok && dst != owner {
				return nil, nil
			}
			moves[count.EventKey] = owner
		}
	}
	if !matched || int64(len(moves)) != proofs.Origins {
		return nil, nil
	}
	return moves, nil
}

func applyQuotaCorrections(ctx context.Context, q *sqlcgen.Queries, approved, current quotaPlan, summary *WriteSummary) error {
	summary.AmbiguousQuotaPairs = current.ambiguous
	if len(current.moves) == 0 {
		return nil
	}
	if err := preserveHighWater(ctx, q); err != nil {
		return err
	}
	for id, moves := range current.moves {
		if !maps.Equal(approved.moves[id], moves) {
			return errNeedsCorrectionBackup
		}
		for key, owner := range moves {
			if err := q.TransferOrigin(ctx, sqlcgen.TransferOriginParams{Keeper: owner, PreviousOwner: id, Kind: "native_file", OriginKey: key}); err != nil {
				return err
			}
		}
		// The replay alias must stay available to future count-only calls.
		if err := q.RemoveEventAliases(ctx, id); err != nil {
			return err
		}
		if err := q.DeleteMeta(ctx, nativeWinnerKey(id)); err != nil {
			return err
		}
		if err := q.RemoveEvent(ctx, id); err != nil {
			return err
		}
		summary.Deleted++
	}
	return nil
}
