// Package sqliteengine owns connection settings and protected SQLite snapshots.
package sqliteengine

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"
	sqliteioutil "github.com/ncruces/go-sqlite3/util/ioutil"
	"github.com/ncruces/go-sqlite3/vfs/readervfs"
)

const (
	busyTimeout = 5 * time.Second
	retryDelay  = 20 * time.Millisecond
)

// OpenReadWrite opens a single-writer pool, applying the settings to every physical connection.
func OpenReadWrite(path string, retryBudget time.Duration) (*sql.DB, error) {
	return OpenReadWriteChecked(path, retryBudget, nil)
}

// OpenReadWriteChecked inspects a newly opened connection before any change
// to its journal or synchronization settings.
func OpenReadWriteChecked(path string, retryBudget time.Duration, beforeWAL func(*sqlite3.Conn) error) (*sql.DB, error) {
	return openHistory(path, "rwc", "immediate", func(conn *sqlite3.Conn) error {
		if err := conn.BusyTimeout(busyTimeout); err != nil {
			return err
		}
		if beforeWAL != nil {
			if err := beforeWAL(conn); err != nil {
				return err
			}
		}
		deadline := time.Now().Add(retryBudget)
		if err := retryLock(deadline, func() error { return enableWAL(conn) }); err != nil {
			return fmt.Errorf("enable WAL: %w", err)
		}
		return conn.Exec("PRAGMA synchronous=FULL; PRAGMA foreign_keys=ON")
	})
}

// OpenReadOnly opens a read-only database with query_only set on every connection.
func OpenReadOnly(path string, retryBudget time.Duration) (*sql.DB, error) {
	return openHistory(path, "ro", "deferred", func(conn *sqlite3.Conn) error {
		if err := conn.BusyTimeout(busyTimeout); err != nil {
			return err
		}
		return retryLock(time.Now().Add(retryBudget), func() error {
			return conn.Exec("PRAGMA query_only=ON")
		})
	})
}

func openHistory(path, mode, lock string, setup func(*sqlite3.Conn) error) (*sql.DB, error) {
	abs, err := absoluteDBPath(path)
	if err != nil {
		return nil, err
	}
	pathURL := url.URL{Path: filepath.ToSlash(abs)}
	params := url.Values{"mode": {mode}, "_txlock": {lock}}
	db, err := driver.Open("file:"+pathURL.EscapedPath()+"?"+params.Encode(), setup)
	if err != nil {
		return nil, err
	}
	if mode == "rwc" {
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
	}
	if err := db.Ping(); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return db, nil
}

func absoluteDBPath(path string) (string, error) {
	if path == "" || strings.IndexByte(path, 0) >= 0 {
		return "", errors.New("SQLite pathname is empty or contains NUL")
	}
	return filepath.Abs(path)
}

func retryLock(deadline time.Time, action func() error) error {
	for {
		err := action()
		if err == nil || (!errors.Is(err, sqlite3.BUSY) && !errors.Is(err, sqlite3.READONLY)) {
			return err
		}
		if time.Until(deadline) < retryDelay {
			return err
		}
		time.Sleep(retryDelay)
		if !time.Now().Before(deadline) {
			return err
		}
	}
}

func enableWAL(conn *sqlite3.Conn) error {
	stmt, _, err := conn.Prepare("PRAGMA journal_mode=WAL")
	if err != nil {
		return err
	}
	defer stmt.Close()
	if !stmt.Step() {
		if err := stmt.Err(); err != nil {
			return err
		}
		return errors.New("SQLite did not report a journal mode")
	}
	if mode := stmt.ColumnText(0); mode != "wal" {
		return fmt.Errorf("SQLite reported journal_mode=%q, not WAL", mode)
	}
	return stmt.Close()
}

// BeginFrozenReadTx pins the WAL snapshot before returning it to the caller.
func BeginFrozenReadTx(ctx context.Context, db *sql.DB) (*sql.Tx, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	var tables int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema").Scan(&tables); err != nil {
		return nil, errors.Join(err, tx.Rollback())
	}
	return tx, nil
}

// VacuumInto takes an online backup at the given pathname.
func VacuumInto(ctx context.Context, db *sql.DB, path string) error {
	abs, err := absoluteDBPath(path)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, "VACUUM INTO ?", abs)
	return err
}

// Snapshot is an immutable in-memory SQLite connection. Use it from one goroutine at a time.
// Pass only fixed application statements. NO_VTAB constrains queries over
// an untrusted schema, but this API is not a sandbox for arbitrary SQL.
type Snapshot struct {
	conn *sqlite3.Conn
	name string
}

var snapshotCounter atomic.Uint64

// OpenSnapshotReadOnly opens the given database image without touching its source.
func OpenSnapshotReadOnly(raw []byte) (*Snapshot, error) {
	return openSnapshotReadOnly(raw, sqlite3.OpenFlags, configureSnapshot)
}

func openSnapshotReadOnly(
	raw []byte,
	open func(string, sqlite3.OpenFlag) (*sqlite3.Conn, error),
	configure func(*sqlite3.Conn) error,
) (result *Snapshot, err error) {
	if len(raw) < 100 || !bytes.HasPrefix(raw, []byte("SQLite format 3\x00")) {
		return nil, errors.New("invalid SQLite snapshot header")
	}
	img := bytes.Clone(raw)
	img[18], img[19] = 1, 1
	return openSnapshotReader(bytes.NewReader(img), int64(len(img)), open, configure)
}

func openSnapshotReader(
	reader io.ReaderAt, size int64,
	open func(string, sqlite3.OpenFlag) (*sqlite3.Conn, error),
	configure func(*sqlite3.Conn) error,
) (result *Snapshot, err error) {
	name := "tokenscope-snapshot-" + strconv.FormatUint(snapshotCounter.Add(1), 10)
	readervfs.Create(name, sqliteioutil.NewSizeReaderAt(io.NewSectionReader(reader, 0, size)))
	var conn *sqlite3.Conn
	defer func() {
		if result == nil {
			if conn != nil {
				err = errors.Join(err, conn.Close())
			}
			readervfs.Delete(name)
		}
	}()
	conn, err = open("file:"+name+"?vfs=reader&immutable=1", sqlite3.OPEN_READONLY|sqlite3.OPEN_URI)
	if err != nil {
		return nil, err
	}
	if err := configure(conn); err != nil {
		return nil, err
	}
	return &Snapshot{conn: conn, name: name}, nil
}

func configureSnapshot(conn *sqlite3.Conn) error {
	for _, config := range []sqlite3.DBConfig{sqlite3.DBCONFIG_TRUSTED_SCHEMA, sqlite3.DBCONFIG_ENABLE_VIEW} {
		if state, err := conn.Config(config, false); err != nil {
			return err
		} else if state {
			return fmt.Errorf("SQLite snapshot rejected disabling config %d", config)
		}
	}
	return conn.Exec("PRAGMA query_only=ON; PRAGMA temp_store=MEMORY")
}

func (s *Snapshot) prepare(sqlText string) (*sqlite3.Stmt, error) {
	if s.conn == nil {
		return nil, sql.ErrConnDone
	}
	stmt, tail, err := s.conn.PrepareFlags(sqlText, sqlite3.PREPARE_NO_VTAB)
	if err != nil {
		return nil, err
	}
	if stmt == nil {
		return nil, errors.New("empty SQLite snapshot statement")
	}
	if strings.TrimSpace(tail) != "" {
		return nil, errors.Join(errors.New("SQLite snapshot requires exactly one statement"), stmt.Close())
	}
	return stmt, nil
}

// QueryString reads the first column of the first row using NO_VTAB.
func (s *Snapshot) QueryString(sqlText string) (string, error) {
	stmt, err := s.prepare(sqlText)
	if err != nil {
		return "", err
	}
	defer stmt.Close()
	if stmt.Step() {
		return stmt.ColumnText(0), nil
	}
	if err := stmt.Err(); err != nil {
		return "", err
	}
	return "", sql.ErrNoRows
}

// Exec runs a statement through the same restricted prepare path as reads.
func (s *Snapshot) Exec(sqlText string) error {
	stmt, err := s.prepare(sqlText)
	if err != nil {
		return err
	}
	defer stmt.Close()
	return stmt.Exec()
}

// Close releases the connection and removes its temporary VFS registration.
func (s *Snapshot) Close() error {
	if s.conn == nil {
		return nil
	}
	err := s.conn.Close()
	readervfs.Delete(s.name)
	if err == nil {
		s.conn = nil
	}
	return err
}
