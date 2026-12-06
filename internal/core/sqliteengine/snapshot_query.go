package sqliteengine

import (
	"errors"
	"fmt"

	"github.com/ncruces/go-sqlite3"
)

// WithStatement borrows one fixed application statement prepared with
// PREPARE_NO_VTAB. It may be reused and nested with other restricted
// statements on the same snapshot. Do not retain the borrowed statement.
func (s *Snapshot) WithStatement(sqlText string, visit func(*sqlite3.Stmt) error) (err error) {
	stmt, err := s.prepare(sqlText)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, stmt.Close()) }()
	return visit(stmt)
}

// ForEachRow queries a fixed statement. The callback borrows the current row
// only; it must not advance or retain the statement.
func (s *Snapshot) ForEachRow(sqlText string, args []any, visit func(*sqlite3.Stmt) error) error {
	return s.WithStatement(sqlText, func(stmt *sqlite3.Stmt) error {
		return forEachStatementRow(stmt, args, visit)
	})
}

func forEachStatementRow(stmt *sqlite3.Stmt, args []any, visit func(*sqlite3.Stmt) error) error {
	if stmt.BindCount() != len(args) {
		return fmt.Errorf("SQLite snapshot expects %d parameters, got %d", stmt.BindCount(), len(args))
	}
	for i, value := range args {
		var bindErr error
		switch value := value.(type) {
		case nil:
			bindErr = stmt.BindNull(i + 1)
		case string:
			bindErr = stmt.BindText(i+1, value)
		case int:
			bindErr = stmt.BindInt(i+1, value)
		case int64:
			bindErr = stmt.BindInt64(i+1, value)
		case bool:
			bindErr = stmt.BindBool(i+1, value)
		case []byte:
			bindErr = stmt.BindBlob(i+1, value)
		default:
			bindErr = fmt.Errorf("unsupported SQLite snapshot argument %T", value)
		}
		if bindErr != nil {
			return bindErr
		}
	}
	for stmt.Step() {
		if err := visit(stmt); err != nil {
			return err
		}
	}
	return stmt.Err()
}
