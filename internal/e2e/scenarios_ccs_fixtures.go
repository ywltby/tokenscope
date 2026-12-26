package e2e

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/ywltby/tokenscope/internal/core/ccsimport"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
)

const ccsFixtureSchema = `
PRAGMA user_version = 20;
CREATE TABLE proxy_request_logs (
    request_id TEXT PRIMARY KEY, provider_id TEXT NOT NULL, app_type TEXT NOT NULL,
    model TEXT NOT NULL, request_model TEXT, input_tokens INTEGER NOT NULL,
    output_tokens INTEGER NOT NULL, cache_read_tokens INTEGER NOT NULL,
    cache_creation_tokens INTEGER NOT NULL, total_cost_usd TEXT NOT NULL,
    status_code INTEGER NOT NULL, session_id TEXT, created_at INTEGER NOT NULL,
    data_source TEXT NOT NULL, pricing_model TEXT, input_token_semantics INTEGER NOT NULL
);
CREATE TABLE usage_daily_rollups (
    date TEXT NOT NULL, app_type TEXT NOT NULL, provider_id TEXT NOT NULL,
    model TEXT NOT NULL, request_model TEXT NOT NULL DEFAULT '', pricing_model TEXT NOT NULL DEFAULT '',
    request_count INTEGER NOT NULL, success_count INTEGER NOT NULL, input_tokens INTEGER NOT NULL,
    output_tokens INTEGER NOT NULL, cache_read_tokens INTEGER NOT NULL, cache_creation_tokens INTEGER NOT NULL,
    total_cost_usd TEXT NOT NULL, input_token_semantics INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (date, app_type, provider_id, model, request_model, pricing_model)
);
`

const ccsFixtureInsert = `INSERT INTO proxy_request_logs
	VALUES (?,'synthetic','claude','claude-opus-5-5','claude-opus-5-5',?,?,?,?,'0.25',200,?,?,?,'claude-opus-5-5',0)`

func writeCCSFixture(root string) (string, error) {
	path := filepath.Join(root, "sources", "cc-switch", "cc-switch.db")
	return path, writeBusinessSQLite(path, func(tx *sql.Tx) error {
		_, err := tx.Exec(ccsFixtureSchema + `
INSERT INTO usage_daily_rollups
    (date,app_type,provider_id,model,request_count,success_count,input_tokens,output_tokens,
     cache_read_tokens,cache_creation_tokens,total_cost_usd)
    VALUES ('2026-10-05','claude','synthetic','claude-opus-5-5',3,3,900,60,20,10,'1.5');
`)
		if err != nil {
			return err
		}
		ts := time.Date(2026, 10, 6, 1, 0, 0, 0, time.UTC).Unix()
		if _, err := tx.Exec(ccsFixtureInsert, "session:msg-acceptance-1", 1200, 640, 3000, 100, businessClaSession, ts, "claude_session"); err != nil {
			return err
		}
		_, err = tx.Exec(ccsFixtureInsert, "ccs-only-request", 700, 90, 30, 10, "ccs-only-session", ts+3600, "proxy")
		if err != nil {
			return err
		}
		_, err = tx.Exec(`ALTER TABLE proxy_request_logs ADD COLUMN reasoning_effort TEXT;
ALTER TABLE proxy_request_logs ADD COLUMN pricing_tier TEXT;
UPDATE proxy_request_logs SET reasoning_effort='medium',pricing_tier='peak' WHERE request_id='ccs-only-request';`)
		return err
	})
}

func writeCCSMergeFixture(root string) (string, error) {
	if err := writeBusinessRows(filepath.Join(businessClaudeDir(root), "merge.jsonl"),
		businessClaude("merge", "claude-opus-5-5", "2026-10-06T01:00:00Z", businessProjectC, 100, 30, 0, 0, nil),
		businessClaude("merge", "claude-opus-5-5", "2026-10-06T01:00:02Z", businessProjectC, 120, 30, 0, 0, nil)); err != nil {
		return "", err
	}
	path := filepath.Join(root, "sources", "cc-switch", "cc-switch.db")
	return path, writeBusinessSQLite(path, func(tx *sql.Tx) error {
		if _, err := tx.Exec(ccsFixtureSchema); err != nil {
			return err
		}
		ts := time.Date(2026, 10, 6, 1, 0, 0, 0, time.UTC).Unix()
		_, err := tx.Exec(ccsFixtureInsert, "merge-proxy", 100, 30, 0, 0, businessClaSession, ts, "proxy")
		return err
	})
}

// Simulate CCS finishing the session after the isolated proxy-only import.
func addCCSMergeDonor(ctx context.Context, path string) error {
	db, err := sqliteengine.OpenReadWrite(path, time.Second)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, ccsFixtureInsert, "session:merge", 100, 30, 0, 0, businessClaSession, time.Date(2026, 10, 6, 1, 0, 0, 0, time.UTC).Unix(), "session_log")
	return errors.Join(err, db.Close())
}

// Two real imports into the isolated history leave x and y on A, z on B
// and C unclaimed. Startup collects z's terminal. The full source then
// forces y onto B and z onto C, covering C's 50 cache-write tokens.
func writeCCSCorrectionFixture(ctx context.Context, root, historyPath string) (path string, err error) {
	base := time.Date(2026, 10, 6, 1, 0, 0, 0, time.UTC)
	type entry struct {
		id, kind         string
		offset, creation int
	}
	first := []entry{{"a", "proxy", 100, 0}, {"b", "proxy", 650, 0},
		{"session:x", "session_log", 0, 0}, {"session:y", "session_log", 550, 0}, {"session:z", "session_log", 1100, 0}}
	last := []entry{{"c", "proxy", 1200, 50}}
	db, err := history.Open(ctx, historyPath)
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	im := ccsimport.NewImporter(db)
	for _, batch := range []struct {
		name string
		rows []entry
	}{{"first.db", first}, {"last.db", last}, {"cc-switch.db", append(first, last...)}} {
		path = filepath.Join(root, "sources", "cc-switch", batch.name)
		err = writeBusinessSQLite(path, func(tx *sql.Tx) error {
			if _, err := tx.Exec(ccsFixtureSchema); err != nil {
				return err
			}
			for _, row := range batch.rows {
				if _, err := tx.Exec(ccsFixtureInsert, row.id, 100, 30, 0, row.creation, businessClaSession, base.Unix()+int64(row.offset), row.kind); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return "", err
		}
		if batch.name == "cc-switch.db" {
			break
		}
		p, err := im.Preview(ctx, path, ccsimport.PreviewOptions{SourceDayTimezone: "UTC", MaxSourceBytes: 1 << 20, AcceptanceRoot: root})
		if err != nil {
			return "", err
		}
		if _, err = im.Commit(ctx, p.PlanID, history.KeepExisting, false); err != nil {
			return "", err
		}
	}
	z := base.Add(1100 * time.Second)
	return path, writeBusinessRows(filepath.Join(businessClaudeDir(root), "transfer.jsonl"),
		businessClaude("z", "claude-opus-5-5", z.Format(time.RFC3339), businessProjectC, 100, 30, 0, 0, nil),
		businessClaude("z", "claude-opus-5-5", z.Add(2*time.Second).Format(time.RFC3339), businessProjectC, 130, 30, 0, 0, nil))
}

func writeCCSCoverageFixture(ctx context.Context, root string) (string, error) {
	source, err := writeCCSFixture(root)
	if err != nil {
		return "", err
	}
	db, err := sqliteengine.OpenReadWrite(source, time.Second)
	if err != nil {
		return "", err
	}
	_, err = db.ExecContext(ctx, "UPDATE usage_daily_rollups SET date='2026-10-06', request_count=5,success_count=5,input_tokens=8000,output_tokens=4000,cache_read_tokens=10000,cache_creation_tokens=300")
	if err = errors.Join(err, db.Close()); err != nil {
		return "", err
	}
	// Newer, non-overlapping model rows put the covered request past the
	// first 200 detail rows without changing the dry-run import inputs.
	base := time.Date(2026, 10, 6, 4, 0, 0, 0, time.UTC)
	rows := make([]businessJSON, 0, 220)
	for i := range 220 {
		rows = append(rows, businessClaude(fmt.Sprintf("ccs-page-fill-%03d", i), "ccs-pagination-other",
			base.Add(time.Duration(i)*time.Minute).Format(time.RFC3339), businessProjectC, 1000+i, 10, 0, 0, nil))
	}
	return source, writeBusinessRows(filepath.Join(businessClaudeDir(root), "ccs-page-fill.jsonl"), rows...)
}

type ccsHistory struct {
	Requests, Rollups, RollupRequests, Batches int
	RequestTokens, RollupTokens                [4]int
	Timezone, SourceCost                       string
	NativeOverlap, CCSOnly                     int
}

func inspectCCSHistory(ctx context.Context, path string) (ccsHistory, error) {
	var out ccsHistory
	db, err := sqliteengine.OpenReadOnly(path, time.Second)
	if err != nil {
		return out, err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	err = tx.QueryRowContext(ctx, `SELECT count(*), coalesce(sum(CAST(input_tokens AS INTEGER)),0),
	coalesce(sum(CAST(output_tokens AS INTEGER)),0), coalesce(sum(CAST(cache_write_tokens AS INTEGER)),0),
	coalesce(sum(CAST(cache_read_tokens AS INTEGER)),0), coalesce(sum(record_id='msg-acceptance-1'),0),
	coalesce(sum(session_id='ccs-only-session'),0) FROM usage_events`).
		Scan(&out.Requests, &out.RequestTokens[0], &out.RequestTokens[1], &out.RequestTokens[2], &out.RequestTokens[3], &out.NativeOverlap, &out.CCSOnly)
	if err != nil {
		return out, err
	}
	err = tx.QueryRowContext(ctx, `SELECT count(*), coalesce(sum(request_count),0), coalesce(sum(CAST(input_tokens AS INTEGER)),0),
	coalesce(sum(CAST(output_tokens AS INTEGER)),0), coalesce(sum(CAST(cache_write_tokens AS INTEGER)),0),
	coalesce(sum(CAST(cache_read_tokens AS INTEGER)),0), coalesce(group_concat(DISTINCT source_tz),''),
	coalesce(group_concat(source_cost_usd),'') FROM ccs_daily_usage`).
		Scan(&out.Rollups, &out.RollupRequests, &out.RollupTokens[0], &out.RollupTokens[1], &out.RollupTokens[2], &out.RollupTokens[3], &out.Timezone, &out.SourceCost)
	if err != nil {
		return out, err
	}
	err = tx.QueryRowContext(ctx, "SELECT count(*) FROM import_runs WHERE committed_utc IS NOT NULL").Scan(&out.Batches)
	return out, err
}

func businessFileHash(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(raw)), nil
}
