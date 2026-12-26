package ccsimport

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

const readerFixtureRequests = `CREATE TABLE proxy_request_logs(
request_id TEXT, app_type TEXT, model TEXT,
input_tokens INTEGER, output_tokens INTEGER,
cache_read_tokens INTEGER, cache_creation_tokens INTEGER,
created_at INTEGER, data_source TEXT, input_token_semantics INTEGER
)`

const readerFixtureRollups = `CREATE TABLE usage_daily_rollups(
date TEXT, app_type TEXT, provider_id TEXT, model TEXT,
request_count INTEGER, input_tokens INTEGER, output_tokens INTEGER,
cache_read_tokens INTEGER, cache_creation_tokens INTEGER, input_token_semantics INTEGER
)`

func readerFixture(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sqliteengine.OpenReadWrite(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	readerExec(t, db, readerFixtureRequests, readerFixtureRollups)
	return db
}

func readerExec(t *testing.T, db *sql.DB, statements ...string) {
	t.Helper()
	for _, q := range statements {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

func readerClose(t *testing.T, db *sql.DB) {
	t.Helper()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestFrozenReaderSeesOnlyRequiredAndOptionalUsageColumns(t *testing.T) {
	path := filepath.Join(testutil.RecycledTempDir(t), "synthetic-ccs.db")
	db := readerFixture(t, path)
	readerExec(t, db,
		"PRAGMA user_version=11",
		"ALTER TABLE proxy_request_logs ADD COLUMN TOTAL_COST_USD TEXT",
		"ALTER TABLE proxy_request_logs ADD COLUMN request_model TEXT",
		"ALTER TABLE proxy_request_logs ADD COLUMN status_code INTEGER",
		"ALTER TABLE usage_daily_rollups ADD COLUMN request_model TEXT",
		"ALTER TABLE usage_daily_rollups ADD COLUMN total_cost_usd TEXT",
		"CREATE TABLE credentials(witness TEXT)",
		"INSERT INTO credentials VALUES('not-selected')",
		"INSERT INTO proxy_request_logs VALUES('r1','claude','m',7,3,2,1,1770000000,NULL,2,' 0.1234567890123456789 ','do-not-read-request-alias',201)",
		"ALTER TABLE proxy_request_logs ADD COLUMN reasoning_effort TEXT",
		"ALTER TABLE proxy_request_logs ADD COLUMN pricing_tier TEXT",
		"UPDATE proxy_request_logs SET reasoning_effort='high', pricing_tier='peak'",
		"INSERT INTO usage_daily_rollups VALUES('2026-12-01','codex','p','m',2,8,4,0,2,1,'first-alias','0.1234567890123456790')",
		"INSERT INTO usage_daily_rollups VALUES('2026-12-01','codex','p','m',3,9,5,2,3,1,NULL,NULL)",
	)
	readerClose(t, db)
	ctx := context.Background()
	stamp := time.Date(2026, 12, 3, 10, 11, 12, 42, time.FixedZone("synthetic", 8*3600))
	r, err := OpenReader(ctx, path, "", 2<<20, stamp)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.Path() != path || !r.SnapshotStartedUTC().Equal(stamp) || r.SnapshotStartedUTC().Location() != time.UTC {
		t.Fatalf("path/time = %q / %v", r.Path(), r.SnapshotStartedUTC())
	}
	schema, err := r.Schema(ctx)
	if err != nil || schema.UserVersion != 11 || !schema.RequestsTable || !schema.RollupsTable || len(schema.MissingColumns) != 0 {
		t.Fatalf("schema: %+v %v", schema, err)
	}
	requests, err := r.ReadRequests(ctx, 1)
	if err != nil || len(requests) != 1 {
		t.Fatalf("requests: %+v %v", requests, err)
	}
	q := requests[0]
	if q.ReasoningEffort != "high" || q.PricingTier != "peak" {
		t.Fatalf("optional request fields: %+v", q)
	}
	if q.RequestID == nil || *q.RequestID != "r1" || q.DataSource != "proxy" || q.SessionID != nil || q.PricingModel != nil || q.TotalCostUSD == nil || *q.TotalCostUSD != " 0.1234567890123456789 " || q.StatusCode == nil || *q.StatusCode != 201 || q.InputTokenSemantics != 2 {
		t.Errorf("request whitelist/default or raw amount changed: %+v", q)
	}
	rollups, err := r.ReadRollups(ctx, 2)
	if err != nil || len(rollups) != 2 {
		t.Fatalf("rollups: %+v %v", rollups, err)
	}
	if first, second := rollups[0], rollups[1]; first.RequestModel != "first-alias" || first.TotalCostUSD == nil || *first.TotalCostUSD != "0.1234567890123456790" || second.RequestModel != "" || second.TotalCostUSD != nil || first.PricingModel != nil {
		t.Errorf("rollup full key or raw amount changed: %+v", rollups)
	}
	if tooMany, err := r.ReadRequests(ctx, 0); !errors.Is(err, ErrStageLimit) || len(tooMany) != 0 {
		t.Errorf("request row cap = %+v %v", tooMany, err)
	}
	if tooMany, err := r.ReadRollups(ctx, 1); !errors.Is(err, ErrStageLimit) || len(tooMany) != 0 {
		t.Errorf("rollup row cap = %+v %v", tooMany, err)
	}
}

func TestFrozenReaderRejectsSQLiteRealAndBlobMoneyRatherThanCoercing(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		rollup      bool
	}{
		{"REAL", "CAST('0.1234567890123456789' AS REAL)", false},
		{"BLOB", "x'302e313233'", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(testutil.RecycledTempDir(t), "synthetic-ccs.db")
			db := readerFixture(t, path)
			if tc.rollup {
				readerExec(t, db, "ALTER TABLE usage_daily_rollups ADD COLUMN total_cost_usd",
					"INSERT INTO usage_daily_rollups VALUES('2026-12-01','claude','v','m',1,1,0,0,0,2,"+tc.value+")")
			} else {
				readerExec(t, db, "ALTER TABLE proxy_request_logs ADD COLUMN total_cost_usd",
					"INSERT INTO proxy_request_logs VALUES('r','claude','m',1,0,0,0,1770000000,'proxy',2,"+tc.value+")")
			}
			readerClose(t, db)
			ctx := context.Background()
			r, err := OpenReader(ctx, path, "", 2<<20, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			if tc.rollup {
				rows, err := r.ReadRollups(ctx, 2)
				if err == nil || !strings.Contains(err.Error(), "total_cost_usd") || len(rows) != 0 {
					t.Fatalf("coerced forbidden price type %s: %+v %v", tc.name, rows, err)
				}
			} else {
				rows, err := r.ReadRequests(ctx, 2)
				if err == nil || !strings.Contains(err.Error(), "total_cost_usd") || len(rows) != 0 {
					t.Fatalf("coerced forbidden price type %s: %+v %v", tc.name, rows, err)
				}
			}
		})
	}
}

func TestFrozenReaderSchemaAndAcceptanceHaveNoFallback(t *testing.T) {
	base := testutil.RecycledTempDir(t)
	outside, inside := filepath.Join(base, "outside"), filepath.Join(base, "inside")
	for _, path := range []string{outside, inside} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(outside, "synthetic-ccs.db")
	db, err := sqliteengine.OpenReadWrite(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	readerExec(t, db, "CREATE TABLE proxy_request_logs(REQUEST_ID, Model, app_type)")
	readerClose(t, db)
	ctx := context.Background()
	if r, err := OpenReader(ctx, path, inside, 2<<20, time.Time{}); err == nil || r != nil {
		t.Fatalf("out-of-scope source accepted: %v %v", r, err)
	}
	if r, err := OpenReader(ctx, path, "", 0, time.Time{}); !errors.Is(err, sqliteengine.ErrSnapshotTooLarge) || r != nil {
		t.Fatalf("caller did not provide independent cap: %v %v", r, err)
	}
	r, err := OpenReader(ctx, path, "", 2<<20, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	schema, err := r.Schema(ctx)
	want := []string{"proxy_request_logs.input_tokens", "proxy_request_logs.output_tokens", "proxy_request_logs.cache_read_tokens", "proxy_request_logs.cache_creation_tokens", "proxy_request_logs.created_at", "proxy_request_logs.data_source", "proxy_request_logs.input_token_semantics"}
	if err != nil || !schema.RequestsTable || schema.RollupsTable || !reflect.DeepEqual(schema.MissingColumns, want) {
		t.Fatalf("schema whitelist: %+v %v", schema, err)
	}
}
