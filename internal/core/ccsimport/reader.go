package ccsimport

import (
	"context"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/ncruces/go-sqlite3"
	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
)

var (
	ErrSourceBusy   = errors.New("CC Switch 正占用来源库，请关闭 CC Switch 后手动重试")
	ErrStageLimit   = errors.New("超过 CCS 单次预览暂存上限")
	errClosedReader = errors.New("CCS 来源快照已关闭")
)

// Reader holds one immutable, detached projection source for a preview. It
// does not retain source file handles and must be used from one goroutine.
type Reader struct {
	snapshot *sqliteengine.Snapshot
	path     string
	started  time.Time
}

// OpenReader requires a caller-owned cap. FreezeReadOnly protects and reads
// the main file and WAL with read-only OS handles, never opening those
// pathnames in SQLite. In particular it cannot create or change source SHM.
func OpenReader(ctx context.Context, path, acceptanceRoot string, maxBytes int64, now time.Time) (*Reader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if maxBytes <= 0 {
		return nil, fmt.Errorf("%w: CCS 调用方必须指定正的快照字节上限", sqliteengine.ErrSnapshotTooLarge)
	}
	if now.IsZero() {
		now = time.Now()
	}
	started := now.UTC()
	if acceptanceRoot != "" {
		if _, err := discovery.ScopedPath(path, acceptanceRoot); err != nil {
			return nil, fmt.Errorf("CCS 来源未通过验收隔离检查: %w", err)
		}
	}
	if err := acceptance.RecordPath("ccs_open", path, nil); err != nil {
		return nil, err
	}
	frozen, err := sqliteengine.FreezeReadOnlyContext(ctx, path, maxBytes, sqliteengine.FreezeOptions{AllowLiveWAL: true})
	if errors.Is(err, sqliteengine.ErrSharingViolation) {
		return nil, fmt.Errorf("%w: %w", ErrSourceBusy, err)
	}
	if err != nil {
		return nil, fmt.Errorf("只读冻结 CCS 来源库失败: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	snapshot, err := frozen.Open()
	if err != nil {
		return nil, fmt.Errorf("打开 CCS 只读内存快照失败: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, errors.Join(err, snapshot.Close())
	}
	return &Reader{snapshot: snapshot, path: path, started: started}, nil
}

func (r *Reader) Path() string                  { return r.path }
func (r *Reader) SnapshotStartedUTC() time.Time { return r.started }

func (r *Reader) Close() error {
	if r == nil || r.snapshot == nil {
		return nil
	}
	err := r.snapshot.Close()
	r.snapshot = nil
	return err
}

type Schema struct {
	UserVersion    int64    `json:"user_version"`
	RequestsTable  bool     `json:"requests_table"`
	RollupsTable   bool     `json:"rollups_table"`
	MissingColumns []string `json:"missing_columns"`
}

// RawRequest contains only the approved request-level fields.
type RawRequest struct {
	RequestID, SessionID, PricingModel, TotalCostUSD                                                *string
	AppType, Model, DataSource                                                                      string
	ReasoningEffort, PricingTier                                                                    string
	InputTokens, OutputTokens, CacheReadTokens, CacheCreationTokens, CreatedAt, InputTokenSemantics int64
	StatusCode                                                                                      *int64
}

// RawRollup keeps the client model alias because it is part of the CCS day key.
type RawRollup struct {
	Date, AppType, ProviderID, Model, RequestModel                                                     string
	PricingModel, TotalCostUSD                                                                         *string
	RequestCount, InputTokens, OutputTokens, CacheReadTokens, CacheCreationTokens, InputTokenSemantics int64
}

type rawRequest = RawRequest
type rawRollup = RawRollup

const (
	readerRequestTable = "proxy_request_logs"
	readerRollupTable  = "usage_daily_rollups"
)

var requestRequired = []string{"request_id", "app_type", "model", "input_tokens", "output_tokens", "cache_read_tokens", "cache_creation_tokens", "created_at", "data_source", "input_token_semantics"}
var rollupRequired = []string{"date", "app_type", "provider_id", "model", "request_count", "input_tokens", "output_tokens", "cache_read_tokens", "cache_creation_tokens", "input_token_semantics"}

func (r *Reader) Schema(ctx context.Context) (Schema, error) {
	schema := Schema{MissingColumns: []string{}}
	if err := r.each(ctx, "PRAGMA user_version", func(stmt *sqlite3.Stmt) error {
		row := readerRow{stmt: stmt}
		schema.UserVersion = row.integer(0, "user_version")
		return row.err
	}); err != nil {
		return Schema{}, err
	}
	if err := r.each(ctx, "SELECT name FROM sqlite_master WHERE type = 'table'", func(stmt *sqlite3.Stmt) error {
		row := readerRow{stmt: stmt}
		switch row.text(0, "name") {
		case readerRequestTable:
			schema.RequestsTable = true
		case readerRollupTable:
			schema.RollupsTable = true
		}
		return row.err
	}); err != nil {
		return Schema{}, err
	}
	for _, table := range []struct {
		name     string
		present  bool
		required []string
	}{
		{readerRequestTable, schema.RequestsTable, requestRequired},
		{readerRollupTable, schema.RollupsTable, rollupRequired},
	} {
		if !table.present {
			continue
		}
		cols, err := r.columns(ctx, table.name)
		if err != nil {
			return Schema{}, err
		}
		for _, key := range table.required {
			if !cols[key] {
				schema.MissingColumns = append(schema.MissingColumns, table.name+"."+key)
			}
		}
	}
	return schema, nil
}

func (r *Reader) columns(ctx context.Context, table string) (map[string]bool, error) {
	var statement string
	switch table {
	case readerRequestTable:
		statement = `PRAGMA table_info("proxy_request_logs")`
	case readerRollupTable:
		statement = `PRAGMA table_info("usage_daily_rollups")`
	default:
		return nil, errors.New("table is not in the CCS projection")
	}
	cols := make(map[string]bool)
	err := r.each(ctx, statement, func(stmt *sqlite3.Stmt) error {
		row := readerRow{stmt: stmt}
		cols[asciiLowerColumn(row.text(1, "name"))] = true
		return row.err
	})
	return cols, err
}

func asciiLowerColumn(key string) string {
	data := []byte(key)
	for i, b := range data {
		if b >= 'A' && b <= 'Z' {
			data[i] = b + ('a' - 'A')
		}
	}
	return string(data)
}

// optionalColumn accepts only literals from the SELECT whitelist, not actual
// database column names. Unknown optional columns become SQL NULL.
func optionalColumn(cols map[string]bool, name string) string {
	if cols[name] {
		return name
	}
	return "NULL"
}

func (r *Reader) ReadRequests(ctx context.Context, limit int) ([]RawRequest, error) {
	if limit < 0 {
		return nil, fmt.Errorf("%w: 无效的行上限 %d", ErrStageLimit, limit)
	}
	cols, err := r.columns(ctx, readerRequestTable)
	if err != nil {
		return nil, err
	}
	statement := fmt.Sprintf(`SELECT request_id, app_type, model, %s, %s, input_tokens, output_tokens,
 cache_read_tokens, cache_creation_tokens, %s, created_at, COALESCE(data_source, 'proxy'), %s, input_token_semantics, %s, %s
 FROM proxy_request_logs`,
		optionalColumn(cols, "session_id"), optionalColumn(cols, "pricing_model"),
		optionalColumn(cols, "total_cost_usd"), optionalColumn(cols, "status_code"),
		optionalColumn(cols, "reasoning_effort"), optionalColumn(cols, "pricing_tier"))
	rows := make([]RawRequest, 0)
	err = r.each(ctx, statement, func(stmt *sqlite3.Stmt) error {
		if len(rows) >= limit {
			return stageLimit(len(rows)+1, limit, "请求明细")
		}
		row := readerRow{stmt: stmt}
		record := RawRequest{
			RequestID:           row.optionalText(0, "request_id"),
			AppType:             row.text(1, "app_type"),
			Model:               row.text(2, "model"),
			SessionID:           row.optionalText(3, "session_id"),
			PricingModel:        row.optionalText(4, "pricing_model"),
			InputTokens:         row.integer(5, "input_tokens"),
			OutputTokens:        row.integer(6, "output_tokens"),
			CacheReadTokens:     row.integer(7, "cache_read_tokens"),
			CacheCreationTokens: row.integer(8, "cache_creation_tokens"),
			TotalCostUSD:        row.optionalText(9, "total_cost_usd"),
			CreatedAt:           row.integer(10, "created_at"),
			DataSource:          row.text(11, "data_source"),
			StatusCode:          row.optionalInteger(12, "status_code"),
			InputTokenSemantics: row.integer(13, "input_token_semantics"),
			ReasoningEffort:     row.setting(14),
			PricingTier:         row.setting(15),
		}
		if row.err != nil {
			return row.err
		}
		rows = append(rows, record)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

func (r *Reader) ReadRollups(ctx context.Context, limit int) ([]RawRollup, error) {
	if limit < 0 {
		return nil, fmt.Errorf("%w: 无效的行上限 %d", ErrStageLimit, limit)
	}
	cols, err := r.columns(ctx, readerRollupTable)
	if err != nil {
		return nil, err
	}
	statement := fmt.Sprintf(`SELECT date, app_type, provider_id, model, %s, %s, request_count,
 input_tokens, output_tokens, cache_read_tokens, cache_creation_tokens, input_token_semantics, %s
 FROM usage_daily_rollups`,
		optionalColumn(cols, "request_model"), optionalColumn(cols, "pricing_model"),
		optionalColumn(cols, "total_cost_usd"))
	rows := make([]RawRollup, 0)
	err = r.each(ctx, statement, func(stmt *sqlite3.Stmt) error {
		if len(rows) >= limit {
			return stageLimit(len(rows)+1, limit, "日汇总")
		}
		row := readerRow{stmt: stmt}
		record := RawRollup{
			Date:                row.text(0, "date"),
			AppType:             row.text(1, "app_type"),
			ProviderID:          row.text(2, "provider_id"),
			Model:               row.text(3, "model"),
			PricingModel:        row.optionalText(5, "pricing_model"),
			RequestCount:        row.integer(6, "request_count"),
			InputTokens:         row.integer(7, "input_tokens"),
			OutputTokens:        row.integer(8, "output_tokens"),
			CacheReadTokens:     row.integer(9, "cache_read_tokens"),
			CacheCreationTokens: row.integer(10, "cache_creation_tokens"),
			InputTokenSemantics: row.integer(11, "input_token_semantics"),
			TotalCostUSD:        row.optionalText(12, "total_cost_usd"),
		}
		if v := row.optionalText(4, "request_model"); v != nil {
			record.RequestModel = *v
		}
		if row.err != nil {
			return row.err
		}
		rows = append(rows, record)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

func stageLimit(count, limit int, what string) error {
	return fmt.Errorf("来源库%s超过暂存上限（%d > %d）：请缩小来源范围后分批导入: %w", what, count, limit, ErrStageLimit)
}

func (r *Reader) each(ctx context.Context, fixedSQL string, visit func(*sqlite3.Stmt) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if r == nil || r.snapshot == nil {
		return errClosedReader
	}
	return r.snapshot.ForEachRow(fixedSQL, nil, func(stmt *sqlite3.Stmt) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return visit(stmt)
	})
}

type readerRow struct {
	stmt *sqlite3.Stmt
	err  error
}

// Settings are optional evidence. Malformed metadata cannot reject valid usage.
func (r *readerRow) setting(i int) string {
	if r.stmt.ColumnType(i) == sqlite3.TEXT {
		if v := r.stmt.ColumnText(i); len(v) <= 64 && utf8.ValidString(v) {
			return v
		}
	}
	return ""
}

func (r *readerRow) text(i int, column string) string {
	if value := r.optionalText(i, column); value != nil {
		return *value
	}
	if r.err == nil {
		r.err = fmt.Errorf("CCS 列 %s 不能为 NULL", column)
	}
	return ""
}

func (r *readerRow) optionalText(i int, column string) *string {
	if r.err != nil {
		return nil
	}
	kind := r.stmt.ColumnType(i)
	switch kind {
	case sqlite3.NULL:
		return nil
	case sqlite3.TEXT:
		value := r.stmt.ColumnText(i)
		if !utf8.ValidString(value) {
			r.err = fmt.Errorf("CCS 列 %s 不是合法的 UTF-8 TEXT", column)
			return nil
		}
		return &value
	default:
		r.err = fmt.Errorf("CCS 列 %s 必须为 TEXT（实际 SQLite 存储类别 %v）", column, kind)
		return nil
	}
}

func (r *readerRow) integer(i int, column string) int64 {
	if value := r.optionalInteger(i, column); value != nil {
		return *value
	}
	if r.err == nil {
		r.err = fmt.Errorf("CCS 列 %s 不能为 NULL", column)
	}
	return 0
}

func (r *readerRow) optionalInteger(i int, column string) *int64 {
	if r.err != nil {
		return nil
	}
	kind := r.stmt.ColumnType(i)
	switch kind {
	case sqlite3.NULL:
		return nil
	case sqlite3.INTEGER:
		value := r.stmt.ColumnInt64(i)
		return &value
	default:
		r.err = fmt.Errorf("CCS 列 %s 必须为 INTEGER（实际 SQLite 存储类别 %v）", column, kind)
		return nil
	}
}
