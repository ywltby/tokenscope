// Package cache migrates the final Rust cache format into Go history once.
// The source cache and sidecars remain read-only.
package cache

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ncruces/go-sqlite3"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
)

// SchemaVersion is the final legacy cache format in the Rust baseline.
const SchemaVersion = "12"

// LegacyOptions explicitly bounds snapshot memory and supplies the model
// identity logic shared by the application's other ingestion routes.
type LegacyOptions struct {
	MaxBytes      int64
	ModelIdentity func(raw string) string
}

// LegacyMigrationReport reports disposed rows without reading source logs.
type LegacyMigrationReport struct {
	Files      uint64 `json:"files"`
	EventsSeen uint64 `json:"events_seen"`
	Inserted   uint64 `json:"inserted"`
	Updated    uint64 `json:"updated"`
	Unchanged  uint64 `json:"unchanged"`
	Conflicts  uint64 `json:"conflicts"`
	Stale      uint64 `json:"stale"`
	Rejected   uint64 `json:"rejected"`
}

// MigrateLegacy applies recovered facts and the one-time marker atomically.
// An already-completed migration returns a nil report. A missing or empty
// legacy cache completes the migration without adding facts.
func MigrateLegacy(ctx context.Context, db *history.DB, path string, opts LegacyOptions) (*LegacyMigrationReport, error) {
	done, err := db.LegacyMigrated(ctx)
	if err != nil || done {
		return nil, err
	}
	var report LegacyMigrationReport
	rows, err := readLegacy(ctx, path, opts, &report)
	if err != nil {
		return nil, err
	}
	result, migratedNow, err := db.ApplyLegacy(ctx, rows)
	if err != nil || !migratedNow {
		return nil, err
	}
	report.Inserted, report.Updated, report.Unchanged = result.Inserted, result.Updated, result.Unchanged
	report.Conflicts, report.Stale = result.Conflicts, result.Stale
	return &report, nil
}

type legacyFile struct {
	id   int64
	app  model.AgentKind
	path string
}

func readLegacy(ctx context.Context, path string, opts LegacyOptions, report *LegacyMigrationReport) (_ []history.EventWrite, err error) {
	snapshot, err := sqliteengine.CaptureReadOnly(path, opts.MaxBytes)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, sqliteengine.ErrEmptySnapshot) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("只读打开遗留缓存失败 %q：%w", path, err)
	}
	defer func() { err = errors.Join(err, snapshot.Close()) }()

	var filesExist, eventsExist bool
	err = snapshot.ForEachRow("SELECT name FROM sqlite_schema WHERE type='table' AND name IN ('files','events')", nil, func(row *sqlite3.Stmt) error {
		switch row.ColumnText(0) {
		case "files":
			filesExist = true
		case "events":
			eventsExist = true
		}
		return nil
	})
	if err != nil || !filesExist || !eventsExist {
		return nil, err
	}

	fcols, err := legacyColumns(snapshot, "PRAGMA table_info(files)")
	if err != nil {
		return nil, err
	}
	ecols, err := legacyColumns(snapshot, "PRAGMA table_info(events)")
	if err != nil {
		return nil, err
	}
	fquery := "SELECT id,agent," + legacyCol(fcols, "root", "''") + ",path," +
		legacyCol(fcols, "context_rev", "''") + ",size,mtime_ms FROM files ORDER BY id"

	var files []legacyFile
	err = snapshot.ForEachRow(fquery, nil, func(row *sqlite3.Stmt) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		// The historical shape requires these columns, even metadata
		// not used to construct an event identity.
		if err := checkLegacyRow(row, "ittttii"); err != nil {
			return err
		}
		agent := row.ColumnText(1)
		if agent == "claude" { // v3 spelling.
			agent = string(model.ClaudeCode)
		}
		app, err := model.ParseAgentKind(agent)
		if err != nil {
			return err
		}
		files = append(files, legacyFile{id: row.ColumnInt64(0), app: app, path: row.ColumnText(3)})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("读取遗留缓存文件登记：%w", err)
	}
	report.Files = uint64(len(files))

	equery := "SELECT ts,record_id,model,session_id,project," +
		legacyCol(ecols, "session_initial_cwd", "NULL") + "," + legacyCol(ecols, "event_cwd", "NULL") + "," +
		legacyCol(ecols, "line", "0") + ",input,output,cache_write,cache_read," +
		legacyCol(ecols, "cache_write_5m", "NULL") + "," + legacyCol(ecols, "cache_write_1h", "NULL") +
		" FROM events WHERE file_id=? ORDER BY rowid"

	var writes []history.EventWrite
	for _, file := range files {
		var position uint64
		err := snapshot.ForEachRow(equery, []any{file.id}, func(row *sqlite3.Stmt) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := checkLegacyRow(row, "tttttTTiiiiiII"); err != nil {
				return err
			}
			line := row.ColumnInt64(7)
			input, output, cw, cr := row.ColumnInt64(8), row.ColumnInt64(9), row.ColumnInt64(10), row.ColumnInt64(11)
			if line < 0 || input < 0 || output < 0 || cw < 0 || cr < 0 {
				// Rust rejected these while reading the file, not during
				// event conversion. They consume no fallback position.
				report.Rejected++
				return nil
			}

			slot := position
			if line > 0 {
				slot = uint64(line)
			}
			position++
			report.EventsSeen++

			ev := model.UsageEvent{
				Agent: file.app, Model: row.ColumnText(2), SessionID: row.ColumnText(3), Project: row.ColumnText(4),
				RecordID: row.ColumnText(1), SessionInitialCWD: legacyNullableText(row, 5), EventCWD: legacyNullableText(row, 6),
				InputTokens: uint64(input), OutputTokens: uint64(output), CacheWriteTokens: uint64(cw), CacheReadTokens: uint64(cr),
			}
			if row.ColumnType(12) != sqlite3.NULL && row.ColumnType(13) != sqlite3.NULL {
				a, b := row.ColumnInt64(12), row.ColumnInt64(13)
				if (b > 0 && a > math.MaxInt64-b) || (b < 0 && a < math.MinInt64-b) {
					return errors.New("遗留缓存写分项超出有符号整数范围")
				}
				if a+b == cw {
					// Negative signed buckets that otherwise match the
					// total could not pass the Rust history transaction.
					if a < 0 || b < 0 {
						return errors.New("遗留缓存写分项为负数")
					}
					ev.CacheWrite5m, ev.CacheWrite1h, ev.CacheWriteSplitKnown = uint64(a), uint64(b), true
				}
			}
			ts, err := parseLegacyTimestamp(row.ColumnText(0))
			if err != nil || strings.TrimSpace(ev.Model) == "" || ev.ValidateBuckets() != nil {
				report.Rejected++
				return nil
			}
			ev.TS = ts

			if opts.ModelIdentity == nil {
				return errors.New("遗留缓存迁移需要已接线的模型身份函数")
			}
			identity := opts.ModelIdentity(ev.Model)
			if strings.TrimSpace(identity) == "" {
				return errors.New("遗留缓存事件的模型身份不能为空")
			}
			writes = append(writes, legacyWrite(ev, file, slot, identity))
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("读取遗留缓存文件 %q 的事件：%w", file.path, err)
		}
	}
	return writes, nil
}

func legacyWrite(ev model.UsageEvent, file legacyFile, slot uint64, identity string) history.EventWrite {
	key := "legacy-cache|" + string(ev.Agent) + "|" + file.path + "|" + strconv.FormatUint(slot, 10)
	w := history.EventWrite{
		EventKey: key, App: ev.Agent, TS: ev.TS, ObservedAt: ev.TS,
		ModelRaw: ev.Model, ModelIdentity: identity,
		SessionID: legacyNonempty(ev.SessionID), RecordID: legacyNonempty(ev.RecordID), ProjectKey: legacyNonempty(ev.Project),
		SessionInitialCWD: ev.SessionInitialCWD, EventCWD: ev.EventCWD,
		Tokens: ev.TokenCounts(), Precedence: history.NativeLog,
		Origins: []history.EventOrigin{{Kind: "legacy_cache", Key: key, App: ev.Agent}},
	}
	scheme, value, ok := ev.NativeIdentity()
	if !ok && ev.Agent == model.Codex && ev.SessionID != "" && ev.Model != "" {
		scheme, value, ok = "codex-usage", fmt.Sprintf("%s|%s|%d|%d|%d|%d", ev.SessionID, ev.Model,
			ev.InputTokens, ev.OutputTokens, ev.CacheWriteTokens, ev.CacheReadTokens), true
	}
	if ok {
		w.Aliases = []history.EventAlias{{App: ev.Agent, Scheme: scheme, Value: value}}
	}
	return w
}

func legacyColumns(snapshot *sqliteengine.Snapshot, statement string) (map[string]bool, error) {
	out := make(map[string]bool)
	err := snapshot.ForEachRow(statement, nil, func(row *sqlite3.Stmt) error {
		out[row.ColumnText(1)] = true
		return nil
	})
	return out, err
}

// All names/defaults here are fixed program literals. Results of PRAGMA are
// used only as membership tests, never interpolated as identifiers.
func legacyCol(cols map[string]bool, name, fallback string) string {
	if cols[name] {
		return name
	}
	return fallback
}

// checkLegacyRow implements rusqlite's typed r.get contract instead of
// relying on SQLite's coercion (which would turn NULL or text into zero).
// Uppercase allows NULL for columns added in later cache formats.
func checkLegacyRow(row *sqlite3.Stmt, layout string) error {
	for i := range len(layout) {
		kind, want := row.ColumnType(i), layout[i]
		if kind == sqlite3.NULL && (want == 'T' || want == 'I') {
			continue
		}
		if want == 't' || want == 'T' {
			if kind == sqlite3.TEXT && utf8.ValidString(row.ColumnText(i)) {
				continue
			}
		} else if kind == sqlite3.INTEGER {
			continue
		}
		return fmt.Errorf("遗留缓存列 %q 的 SQLite 类型或文本编码不合法（类型 %v）", row.ColumnName(i), kind)
	}
	return nil
}

func legacyNullableText(row *sqlite3.Stmt, i int) *string {
	if row.ColumnType(i) == sqlite3.NULL {
		return nil
	}
	text := row.ColumnText(i)
	return &text
}

func legacyNonempty(text string) *string {
	if text == "" {
		return nil
	}
	return &text
}

func parseLegacyTimestamp(raw string) (time.Time, error) {
	ts, err := time.Parse(time.RFC3339Nano, raw)
	if err == nil {
		return ts.UTC(), nil
	}
	// Jiff's timestamp display uses six digits with a minus sign for
	// years before zero. Go's RFC3339 parser only accepts unsigned years.
	if len(raw) < 8 || raw[0] != '-' || raw[7] != '-' {
		return time.Time{}, err
	}
	year, yearErr := strconv.ParseUint(raw[1:7], 10, 16)
	if yearErr != nil || year == 0 || year > 9999 {
		return time.Time{}, err
	}
	parsed, parseErr := time.Parse(time.RFC3339Nano, "0000"+raw[7:])
	if parseErr != nil {
		return time.Time{}, err
	}
	_, offset := parsed.Zone()
	wall := time.Date(-int(year), parsed.Month(), parsed.Day(), parsed.Hour(), parsed.Minute(),
		parsed.Second(), parsed.Nanosecond(), time.FixedZone("", offset))
	if wall.Month() != parsed.Month() || wall.Day() != parsed.Day() {
		return time.Time{}, err
	}
	return wall.UTC(), nil
}
