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
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ncruces/go-sqlite3"
	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
)

const generationKey = "generation"
const legacyMigrationKey = "legacy_cache_migration"

// DB owns the app-managed writer and a separate reader pool. A frozen reader
// can coexist with a writer in WAL mode without pinning the sole writer slot.
type DB struct {
	lastAppend atomic.Pointer[appendBatch]
	db         *sql.DB
	reader     *sql.DB
	path       string
	clock      func() time.Time
}

func Open(ctx context.Context, path string) (*DB, error) {
	return OpenWithClock(ctx, path, time.Now)
}

// OpenWithClock controls persisted audit timestamps, not busy timeouts,
// retry deadlines, backup names or stored event timestamps.
func OpenWithClock(ctx context.Context, path string, clock func() time.Time) (*DB, error) {
	if clock == nil {
		clock = time.Now
	}
	// The acceptance build rejects out-of-root paths before even resolving
	// symlinks or inspecting any parent.
	if err := acceptance.RecordPath("history_open", path, nil); err != nil {
		return nil, err
	}
	path, key, err := normalizeHistoryPath(path)
	if err != nil {
		return nil, err
	}
	defer lockMigrationPath(key)()
	if err := preflightSchema(ctx, path); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, fmt.Errorf("创建历史库目录：%w", err)
	}
	writer, err := sqliteengine.OpenReadWriteChecked(path, migrationBudget, checkSupportedSchema)
	if err != nil {
		return nil, err
	}
	if err := migrateAt(ctx, writer, path, clock); err != nil {
		return nil, errors.Join(err, writer.Close())
	}
	reader, err := sqliteengine.OpenReadOnly(path, migrationBudget)
	if err != nil {
		return nil, errors.Join(err, writer.Close())
	}
	return &DB{db: writer, reader: reader, path: path, clock: clock}, nil
}

func preflightSchema(ctx context.Context, path string) error {
	version, err := sqliteengine.ReadFrozenUserVersion(path)
	switch {
	case err == nil:
		return supportedSchema(version)
	case errors.Is(err, fs.ErrNotExist):
		// Only a fresh application history file can be created here.
		return nil
	case !errors.Is(err, sqliteengine.ErrSharingViolation):
		return fmt.Errorf("只读预检历史库结构：%w", err)
	}
	// This fallback is exclusively for the application-owned history database
	// while held by a writer. It must not be added to external SQLite readers.
	reader, err := sqliteengine.OpenReadOnly(path, migrationBudget)
	if err != nil {
		return fmt.Errorf("只读预检正在使用的历史库：%w", err)
	}
	err = reader.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version)
	if err := errors.Join(err, reader.Close()); err != nil {
		return fmt.Errorf("读取正在使用的历史库结构版本：%w", err)
	}
	return supportedSchema(version)
}

func supportedSchema(version int64) error {
	if version > SchemaVersion {
		return fmt.Errorf("历史库结构版本 %d 高于支持的 %d，请使用较新版本打开", version, SchemaVersion)
	}
	return nil
}

// The disk preflight normally rejects the new schema before reaching this
// callback. Recheck on the physical connection and suppress a close-time
// checkpoint if another process upgraded it between the two opens.
func checkSupportedSchema(conn *sqlite3.Conn) error {
	if _, err := conn.Config(sqlite3.DBCONFIG_NO_CKPT_ON_CLOSE, true); err != nil {
		return err
	}
	stmt, _, err := conn.Prepare("PRAGMA user_version")
	if err != nil {
		return err
	}
	defer stmt.Close()
	if !stmt.Step() {
		if err := stmt.Err(); err != nil {
			return err
		}
		return errors.New("SQLite did not return user_version")
	}
	if err := supportedSchema(stmt.ColumnInt64(0)); err != nil {
		return err
	}
	if err := stmt.Close(); err != nil {
		return err
	}
	_, err = conn.Config(sqlite3.DBCONFIG_NO_CKPT_ON_CLOSE, false)
	return err
}

func normalizeHistoryPath(path string) (resolved, key string, err error) {
	if path == "" || strings.IndexByte(path, 0) >= 0 {
		return "", "", errors.New("invalid history pathname")
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return "", "", err
	}
	// Resolve the longest existing prefix, retaining the missing tail.
	// This is the same bucket before and after initial directory creation.
	var missing []string
	for {
		resolved, err = filepath.EvalSymlinks(path)
		if err == nil {
			break
		}
		parent := filepath.Dir(path)
		if parent == path || !errors.Is(err, fs.ErrNotExist) {
			return "", "", err
		}
		missing = append(missing, filepath.Base(path))
		path = parent
	}
	for i := len(missing) - 1; i >= 0; i-- {
		resolved = filepath.Join(resolved, missing[i])
	}
	key = resolved
	if runtime.GOOS == "windows" {
		key = strings.ToLower(key)
	}
	return resolved, key, nil
}

type pathLock struct {
	mutex sync.Mutex
	users int
}

type pathLockSet struct {
	mu    sync.Mutex
	paths map[string]*pathLock
}

var migrations, collectedWrites pathLockSet

func lockMigrationPath(key string) func() {
	return migrations.lock(key)
}

func (set *pathLockSet) lock(key string) func() {
	set.mu.Lock()
	if set.paths == nil {
		set.paths = make(map[string]*pathLock)
	}
	lock := set.paths[key]
	if lock == nil {
		lock = &pathLock{}
		set.paths[key] = lock
	}
	lock.users++
	set.mu.Unlock()
	lock.mutex.Lock()
	return func() {
		lock.mutex.Unlock()
		set.mu.Lock()
		lock.users--
		if lock.users == 0 {
			delete(set.paths, key)
		}
		set.mu.Unlock()
	}
}

func (d *DB) utcNow() string {
	if d.clock == nil {
		return time.Now().UTC().Format(time.RFC3339Nano)
	}
	return d.clock().UTC().Format(time.RFC3339Nano)
}

func (d *DB) Close() error { return errors.Join(d.reader.Close(), d.db.Close()) }
func (d *DB) Path() string { return d.path }

func (d *DB) Generation(ctx context.Context) (uint64, error) {
	return readGeneration(ctx, sqlcgen.New(d.reader))
}

func (d *DB) SetMeta(ctx context.Context, key, value string) error {
	return sqlcgen.New(d.db).UpsertMeta(ctx, sqlcgen.UpsertMetaParams{Key: key, Value: value})
}

func readGeneration(ctx context.Context, q *sqlcgen.Queries) (uint64, error) {
	raw, err := q.GetMeta(ctx, generationKey)
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(raw, 10, 64)
}

func bumpGeneration(ctx context.Context, q *sqlcgen.Queries) error {
	generation, err := readGeneration(ctx, q)
	if err != nil {
		return err
	}
	next, err := model.CheckedAddU64(generation, 1)
	if err != nil {
		return err
	}
	// Drop derived labels and totals in the same transaction as any
	// correction or removal of the underlying facts.
	if err := q.DeleteMeta(ctx, "dashboard_summary"); err != nil {
		return err
	}
	return q.UpsertMeta(ctx, sqlcgen.UpsertMetaParams{Key: generationKey, Value: strconv.FormatUint(next, 10)})
}

func legacyMigrated(ctx context.Context, q *sqlcgen.Queries) (bool, error) {
	value, err := q.GetMeta(ctx, legacyMigrationKey)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return value == "done", err
}

func (d *DB) LegacyMigrated(ctx context.Context) (bool, error) {
	return legacyMigrated(ctx, sqlcgen.New(d.reader))
}

type ReadSnapshot struct {
	owner *DB
	tx    *sql.Tx
	q     *sqlcgen.Queries
	path  string
}

func (d *DB) ReadSnapshot(ctx context.Context) (*ReadSnapshot, error) {
	tx, err := sqliteengine.BeginFrozenReadTx(ctx, d.reader)
	if err != nil {
		return nil, err
	}
	return &ReadSnapshot{tx: tx, q: sqlcgen.New(d.reader).WithTx(tx), path: d.path, owner: d}, nil
}

func (s *ReadSnapshot) Close() error {
	err := s.tx.Rollback()
	if errors.Is(err, sql.ErrTxDone) {
		return nil
	}
	return err
}

func (s *ReadSnapshot) Generation(ctx context.Context) (uint64, error) {
	return readGeneration(ctx, s.q)
}

type Row sqlcgen.UsageEvent

// RowWindow sets an optional agent filter and exact inclusive/exclusive UTC bounds.
type RowWindow struct {
	Start, End   *time.Time
	App          *model.AgentKind
	DisabledApps model.DisabledApps
}

func (w RowWindow) apps() QueryApps { return QueryApps{Agent: w.App, Disabled: w.DisabledApps} }

const MaxScanBatch = 1024

func (s *ReadSnapshot) ForEachRowBatchWindow(ctx context.Context, window RowWindow, batch int, visit func([]Row) error) error {
	if batch <= 0 || batch > MaxScanBatch {
		return fmt.Errorf("history scan batch must be in [1,%d]", MaxScanBatch)
	}
	start, end := int64(math.MinInt64), int64(math.MaxInt64)
	startNano, endNano := int64(0), int64(999999999)
	if window.Start != nil {
		start, startNano = window.Start.Unix(), int64(window.Start.Nanosecond())
	}
	if window.End != nil {
		end, endNano = window.End.Unix(), int64(window.End.Nanosecond())
	}
	if end < start || (end == start && endNano <= startNano) {
		return nil
	}
	p := sqlcgen.ScanEventsPageParams{
		Apps:        window.apps().json(),
		WindowStart: start, WindowEnd: end,
		AfterSecond: start, AfterNanos: startNano - 1, AfterID: math.MaxInt64, BatchSize: int64(batch),
	}
	for {
		// Seek to the cursor second without skipping rows tied at that second.
		p.WindowStart = max(start, p.AfterSecond)
		rows, err := s.q.ScanEventsPage(ctx, p)
		if err != nil || len(rows) == 0 {
			return err
		}
		last := rows[len(rows)-1]
		p.AfterSecond, p.AfterNanos, p.AfterID = last.TsSeconds, last.TsNanos, last.ID
		for len(rows) > 0 && (rows[len(rows)-1].TsSeconds > end || (rows[len(rows)-1].TsSeconds == end && rows[len(rows)-1].TsNanos >= endNano)) {
			rows = rows[:len(rows)-1]
		}
		if len(rows) != 0 {
			batch := make([]Row, len(rows))
			for i := range rows {
				batch[i] = Row(rows[i])
			}
			if err := visit(batch); err != nil {
				return err
			}
		}
		if len(rows) < batch {
			return nil
		}
	}
}
