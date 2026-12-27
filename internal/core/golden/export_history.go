package golden

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"time"

	"github.com/ncruces/go-sqlite3"
	"github.com/ywltby/tokenscope/internal/core/ccsimport"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
)

func importFixtures(ctx context.Context, root, path string, rows []importPlan, at time.Time) error {
	if len(rows) == 0 {
		return nil
	}
	clock := func() time.Time { return at }
	db, err := history.OpenWithClock(ctx, path, clock)
	if err != nil {
		return err
	}
	defer db.Close()
	i := ccsimport.NewImporterWithClock(db, clock)
	for _, plan := range rows {
		src, err := fixturePath(root, plan.Path)
		if err != nil {
			return err
		}
		if plan.Timezone == "" {
			return errors.New("CCS fixture must name its source timeframe")
		}
		r, err := i.Preview(ctx, src, ccsimport.PreviewOptions{AcceptanceRoot: root, MaxSourceBytes: 64 << 20, SourceDayTimezone: plan.Timezone})
		if err != nil {
			return err
		}
		if _, err = i.Commit(ctx, r.PlanID, history.TakeSource, true); err != nil {
			return err
		}
	}
	return nil
}

type storedKeyEvidence struct {
	ID       int64
	App, Raw string
}

func loadHistoricalKeyEvidence(seed string, db *sqliteengine.Snapshot) (map[storedKeyEvidence]bool, error) {
	keys := make(map[storedKeyEvidence]bool)
	record := func(st *sqlite3.Stmt) error {
		keys[storedKeyEvidence{st.ColumnInt64(0), st.ColumnText(1), st.ColumnText(2)}] = true
		return nil
	}
	// Imported non-native keys are witnessed through their persisted origin
	// tuple; they must not be mistaken for source-file observations.
	if err := db.ForEachRow("SELECT event_id, app, origin_key FROM event_origins WHERE origin_kind IN ('ccs_request','legacy_cache')", nil, record); err != nil {
		return nil, err
	}
	if seed != "" {
		f, err := sqliteengine.CaptureReadOnly(seed, 64<<20)
		if errors.Is(err, fs.ErrNotExist) {
			return keys, nil
		}
		if err != nil {
			return nil, err
		}
		err = f.ForEachRow("SELECT id, app, event_key FROM usage_events", nil, record)
		if err = errors.Join(err, f.Close()); err != nil {
			return nil, err
		}
	}
	return keys, nil
}

func exportHistory(ctx context.Context, path, seed string, w nativeWitnesses) (out map[string]any, err error) {
	f, err := sqliteengine.CaptureReadOnly(path, 64<<20)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	nonNative, err := loadHistoricalKeyEvidence(seed, f)
	if err != nil {
		return nil, err
	}
	out = make(map[string]any)
	err = f.ForEachRow("PRAGMA user_version", nil, func(s *sqlite3.Stmt) error { out["user_version"] = s.ColumnInt64(0); return nil })
	if err != nil {
		return nil, err
	}
	// The frozen v0.11 oracle exports schema 6. Prove the schema 7–14
	// extension is empty for those sources before projecting that shape.
	if out["user_version"] != int64(history.SchemaVersion) {
		return nil, fmt.Errorf("unexpected replay schema %v", out["user_version"])
	}
	if err = f.ForEachRow("SELECT 1 FROM mimo_observations UNION ALL SELECT 1 FROM mimo_session_directories UNION ALL SELECT 1 FROM mimo_import_signatures UNION ALL SELECT 1 FROM mimo_workspaces UNION ALL SELECT 1 FROM mimo_source_signatures UNION ALL SELECT 1 FROM antigravity_ide_groups UNION ALL SELECT 1 FROM antigravity_ide_group_responses LIMIT 1", nil, func(*sqlite3.Stmt) error {
		return errors.New("unexpected optional evidence in legacy replay")
	}); err != nil {
		return nil, err
	}
	out["user_version"] = int64(6)
	tables := [...]struct{ table, order string }{
		{"history_meta", "key"},
		{"source_files", "id"},
		{"usage_events", "id"},
		{"event_aliases", "id"},
		{"event_origins", "id"},
		{"import_runs", "id"},
		{"ccs_daily_usage", "id"},
		{"event_file_observations", "event_id, source_file"},
	}
	for _, tbl := range tables {
		data := []map[string]any{}
		err := f.ForEachRow("SELECT * FROM "+tbl.table+" ORDER BY "+tbl.order, nil, func(st *sqlite3.Stmt) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			record := make(map[string]any, st.ColumnCount())
			for i := 0; i < st.ColumnCount(); i++ {
				col := st.ColumnName(i)
				switch st.ColumnType(i) {
				case sqlite3.NULL:
					record[col] = nil
				case sqlite3.INTEGER:
					record[col] = st.ColumnInt64(i)
				case sqlite3.TEXT:
					record[col] = st.ColumnText(i)
				default:
					return fmt.Errorf("unexpected SQL storage class %v in %s.%s", st.ColumnType(i), tbl.table, col)
				}
			}
			if tbl.table == "usage_events" {
				if record["model_missing"] != int64(0) || record["cwd_evidence"] != "" || record["source_updated_ms"] != int64(0) {
					return errors.New("unexpected schema 7 evidence in legacy request")
				}
				delete(record, "model_missing")
				delete(record, "cwd_evidence")
				delete(record, "source_updated_ms")
				if record["observed_requests"] != int64(0) || record["request_usage"] != "" {
					return errors.New("unexpected session request count in legacy request")
				}
				delete(record, "observed_requests")
				delete(record, "request_usage")
				if record["speed_tier"] != "" || record["reasoning_effort"] != "" || record["effort_from_ccs"] != int64(0) {
					return errors.New("unexpected settings in legacy request")
				}
				delete(record, "effort_from_ccs")
				delete(record, "speed_tier")
				delete(record, "reasoning_effort")
			}
			if tbl.table == "event_file_observations" {
				if record["reasoning_effort"] != "" {
					return errors.New("unexpected effort in legacy observation")
				}
				delete(record, "reasoning_effort")
			}
			keyCol := ""
			switch tbl.table {
			case "usage_events", "event_file_observations":
				keyCol = "event_key"
			case "event_origins":
				keyCol = "origin_key"
			}
			if keyCol != "" {
				raw, ok := record[keyCol].(string)
				app, known := record["app"].(string)
				if !ok || !known {
					return fmt.Errorf("malformed %s key/app", tbl.table)
				}
				nativeOrigin := tbl.table == "event_origins" && record["origin_kind"] == "native_file"
				if tbl.table == "event_file_observations" || nativeOrigin || strings.HasPrefix(raw, "native|") {
					k, err := w.attest(app, raw)
					if err != nil {
						return fmt.Errorf("%s.%s: %w", tbl.table, keyCol, err)
					}
					record[keyCol] = k
				} else if tbl.table == "usage_events" {
					id, ok := record["id"].(int64)
					if !ok || !nonNative[storedKeyEvidence{ID: id, App: app, Raw: raw}] {
						return fmt.Errorf("%s.%s: neither a native witness nor an unchanged historical/imported key: %q", tbl.table, keyCol, raw)
					}
				}
			}
			data = append(data, record)
			return nil
		})
		if err != nil {
			return nil, err
		}
		out[tbl.table] = data
	}
	return out, nil
}
