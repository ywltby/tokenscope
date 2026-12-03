package sqliteengine

import (
	"errors"
	"fmt"

	"github.com/ncruces/go-sqlite3"
)

// ForEachRow executes one fixed application query through the restricted
// prepare path. The statement is borrowed only for the duration of visit;
// do not retain it or use it to advance the cursor.
func (s *Snapshot) ForEachRow(sqlText string, args []any, visit func(*sqlite3.Stmt) error) (err error) {
	stmt, err := s.prepare(sqlText)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, stmt.Close()) }()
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
