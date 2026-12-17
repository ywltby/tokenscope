// Package zcode reads completed attempts from the ZCode CLI SQLite ledger.
package zcode

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ncruces/go-sqlite3"
	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelid"
	"github.com/ywltby/tokenscope/internal/core/source"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/core/source/projectpath"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
)

const (
	ParseRevision        = "zcode-ledger-v3"
	MaxFileEvents        = 100_000
	MaxFileBytes   int64 = 64 << 20
	MaxRoundEvents       = 200_000
	MaxRoundBytes  int64 = 128 << 20
)

var (
	ErrMissingLedger = errors.New("此 ZCode 库没有请求账本")
	ErrSchema        = errors.New("ZCode 请求账本结构不可用")
	ErrStageLimit    = errors.New("ZCode 用量暂存超过预算")
)

// StageLimitError contains the first refused total against the available
// per-file or per-round allowance. Unit is either "bytes" or "events".
type StageLimitError struct {
	Actual, Limit int64
	Unit          string
}

func (e *StageLimitError) Error() string {
	return fmt.Sprintf("%v: %d %s (limit %d)", ErrStageLimit, e.Actual, e.Unit, e.Limit)
}

func (e *StageLimitError) Unwrap() error { return ErrStageLimit }

type Result struct {
	source.FileParse
	Running     bool
	StagedBytes int64
	SizeBytes   uint64
}

// Read borrows the same protected main/WAL view for schema and row queries.
// Only the requested ledger fields survive after source handles are released.
func Read(ctx context.Context, path, acceptanceRoot string, remainingEvents int, remainingBytes int64) (Result, error) {
	return readLedger(ctx, path, acceptanceRoot, remainingEvents, remainingBytes, nil)
}

func readLedger(ctx context.Context, path, acceptanceRoot string, remainingEvents int, remainingBytes int64, stats *sqliteengine.CaptureStats) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if err := discovery.ValidateDatabasePath(path, acceptanceRoot); err != nil {
		return Result{}, err
	}
	if err := acceptance.RecordPath("source_file_read", path, map[string]any{"agent": model.ZCode.String()}); err != nil {
		return Result{}, err
	}
	var result Result
	err := sqliteengine.WithProtectedSnapshot(ctx, path, sqliteengine.FreezeOptions{ExactPath: true, Stats: stats, AllowLiveWAL: true}, func(s *sqliteengine.Snapshot, info sqliteengine.ProtectedSnapshotInfo) error {
		var err error
		result, err = readRows(ctx, s, info.Key, min(remainingEvents, MaxFileEvents), min(remainingBytes, MaxFileBytes))
		result.SizeBytes = info.SizeBytes
		return err
	})
	if err != nil {
		return Result{}, err
	}
	digest, err := ledgerDigest(ctx, result)
	if err != nil {
		return Result{}, err
	}
	result.ContentSHA256 = &digest
	return result, nil
}

// ledgerDigest covers all state consumed downstream. Changes to unrelated
// tables, unused columns, or page layout alone do not invalidate history.
func ledgerDigest(ctx context.Context, r Result) (string, error) {
	slices.SortFunc(r.Events, func(a, b model.UsageEvent) int { return strings.Compare(a.RecordID, b.RecordID) })
	h := sha256.New()
	var word [8]byte
	put := func(n uint64) {
		binary.BigEndian.PutUint64(word[:], n)
		_, _ = h.Write(word[:])
	}
	put(r.Stats.LinesSeen)
	put(r.Stats.BadLines)
	put(r.Stats.SkippedZeroUsage)
	put(r.Stats.Events)
	if r.Running {
		put(1)
	} else {
		put(0)
	}
	for _, e := range r.Events {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if e.ZCodeSessionPresent {
			put(1)
		} else {
			put(0)
		}
		for _, field := range [...]string{e.RecordID, e.SessionID, e.Model, e.Project} {
			put(uint64(len(field)))
			_, _ = io.WriteString(h, field)
		}
		for _, n := range [...]uint64{uint64(e.TS.UnixMilli()), e.InputTokens, e.OutputTokens, e.CacheReadTokens, e.CacheWriteTokens} {
			put(n)
		}
	}
	return hex.EncodeToString(h.Sum(nil)), ctx.Err()
}

const usageProjection = `SELECT m.id,m.session_id,m.model_id,m.started_at,m.status,
	m.input_tokens,m.output_tokens,m.cache_read_input_tokens,m.cache_creation_input_tokens,`

func readRows(ctx context.Context, s *sqliteengine.Snapshot, path string, countLimit int, byteLimit int64) (Result, error) {
	withProject, err := inspectSchema(s)
	if err != nil {
		return Result{}, err
	}
	query := usageProjection + "NULL FROM main.model_usage AS m"
	if withProject {
		// Use exact text identity even when the column declares a different
		// default collation than its primary key. Only text IDs can own a row.
		query = usageProjection + "s.directory FROM main.model_usage AS m LEFT JOIN main.session AS s ON s.id COLLATE BINARY = +m.session_id AND typeof(s.id) = 'text'"
	}
	var r Result
	err = s.ForEachRow(query, nil, func(row *sqlite3.Stmt) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		r.Stats.LinesSeen++
		if row.ColumnType(4) != sqlite3.TEXT {
			r.Stats.BadLines++
			return nil
		}
		switch string(row.ColumnRawText(4)) {
		case "running":
			r.Running = true
			return nil
		case "completed", "error", "cancelled":
		default:
			r.Stats.BadLines++
			return nil
		}
		e, ok := usageEvent(row, path)
		if !ok {
			r.Stats.BadLines++
			return nil
		}
		if e.InputTokens == 0 && e.OutputTokens == 0 && e.CacheReadTokens == 0 && e.CacheWriteTokens == 0 {
			r.Stats.SkippedZeroUsage++
			return nil
		}
		// Conservative retained charge for the event slot, slice growth, text
		// and the downstream native write. SourcePath is shared within a file.
		charge := int64(640) + int64(len(e.RecordID)) + int64(len(e.SessionID)) + int64(len(e.Model)) + int64(len(e.Project))
		if len(r.Events) >= countLimit {
			return &StageLimitError{Actual: int64(len(r.Events)) + 1, Limit: int64(countLimit), Unit: "events"}
		}
		if r.StagedBytes+charge > byteLimit {
			return &StageLimitError{Actual: r.StagedBytes + charge, Limit: byteLimit, Unit: "bytes"}
		}
		r.Events = append(r.Events, e)
		r.StagedBytes += charge
		return nil
	})
	if err != nil {
		return Result{}, err
	}
	r.Stats.Events = uint64(len(r.Events))
	return r, nil
}

func usageEvent(r *sqlite3.Stmt, path string) (model.UsageEvent, bool) {
	var e model.UsageEvent
	id, _, valid := optionalText(r, 0)
	if !valid || strings.TrimSpace(id) == "" {
		return e, false
	}
	session, sessionPresent, valid := optionalText(r, 1)
	if !valid {
		return e, false
	}
	name, _, valid := optionalText(r, 2)
	if !valid {
		return e, false
	}
	if strings.TrimSpace(modelid.IdentityKey(name)) == "" {
		name = model.UnknownModel
	}
	if r.ColumnType(3) != sqlite3.INTEGER || r.ColumnInt64(3) <= 0 {
		return e, false
	}
	ts := time.UnixMilli(r.ColumnInt64(3)).UTC()
	if ts.Year() > 9999 {
		return e, false
	}
	var tokens [4]uint64
	for i := range tokens {
		if r.ColumnType(i+5) != sqlite3.INTEGER || r.ColumnInt64(i+5) < 0 {
			return e, false
		}
		tokens[i] = uint64(r.ColumnInt64(i + 5))
	}
	input, output, read, write := tokens[0], tokens[1], tokens[2], tokens[3]
	if read > input || write > input-read {
		return e, false
	}
	project := model.UnknownProject
	if r.ColumnType(9) == sqlite3.TEXT {
		if normalized, ok := projectpath.Normalize(r.ColumnText(9)); ok {
			project = normalized
		}
	}
	e = model.UsageEvent{Agent: model.ZCode, TS: ts, SessionID: session, ZCodeSessionPresent: sessionPresent, RecordID: id, Model: name, Project: project, SourcePath: path,
		InputTokens: input - read - write, OutputTokens: output, CacheReadTokens: read, CacheWriteTokens: write}
	return e, e.ValidateBuckets() == nil
}

func optionalText(row *sqlite3.Stmt, col int) (text string, present, valid bool) {
	switch row.ColumnType(col) {
	case sqlite3.NULL:
		return "", false, true
	case sqlite3.TEXT:
		value := row.ColumnText(col)
		return value, true, utf8.ValidString(value) && !strings.ContainsRune(value, 0)
	default:
		return "", false, false
	}
}

// Inspect fixed tables and column metadata only. Ordinary stored columns
// exclude views, virtual/shadow tables and generated expressions. Requiring
// the producer's single-column id primary key keeps the join one-to-one.
func inspectSchema(s *sqliteengine.Snapshot) (bool, error) {
	ledger, err := ordinaryTable(s, "PRAGMA main.table_list('model_usage')")
	if err != nil {
		return false, err
	}
	if ledger == "" {
		return false, ErrMissingLedger
	}
	if ledger != "table" {
		return false, ErrSchema
	}
	valid, err := hasColumns(s, "PRAGMA main.table_xinfo('model_usage')", []string{"id", "session_id", "model_id", "started_at", "status", "input_tokens", "output_tokens", "cache_read_input_tokens", "cache_creation_input_tokens"})
	if err != nil || !valid {
		return false, errors.Join(ErrSchema, err)
	}
	session, err := ordinaryTable(s, "PRAGMA main.table_list('session')")
	if err != nil || session != "table" {
		return false, err
	}
	return hasColumns(s, "PRAGMA main.table_xinfo('session')", []string{"id", "directory"})
}

func ordinaryTable(s *sqliteengine.Snapshot, query string) (string, error) {
	var kind string
	err := s.ForEachRow(query, nil, func(row *sqlite3.Stmt) error { kind = row.ColumnText(2); return nil })
	return kind, err
}

func hasColumns(s *sqliteengine.Snapshot, query string, required []string) (bool, error) {
	names := make(map[string]bool, len(required))
	var keyCols int
	var keyedByID bool
	err := s.ForEachRow(query, nil, func(row *sqlite3.Stmt) error {
		name := strings.ToLower(row.ColumnText(1))
		names[name] = row.ColumnInt64(6) == 0
		if row.ColumnInt64(5) > 0 {
			keyCols++
			if name == "id" {
				keyedByID = true
			}
		}
		return nil
	})
	if err != nil || keyCols != 1 || !keyedByID {
		return false, err
	}
	for _, k := range required {
		if !names[k] {
			return false, nil
		}
	}
	return true, nil
}
