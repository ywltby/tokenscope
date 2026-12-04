package integration_test

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/ccsimport"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestPortCCSImportSameOrCopiedSourceRegistersAuditWithoutNewFacts(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	src := portNewCCSFeeSource(t, root, nil)
	portCCSFixtureUpdate(t, src, `ALTER TABLE proxy_request_logs ADD COLUMN session_id TEXT`)
	when := portRollupStamp(t, portFeeDay20+"T02:00:00Z")
	portCCSFixtureUpdate(t, src, `INSERT INTO proxy_request_logs VALUES
('session:msg-a','claude','p1','claude-opus-5-5',100,0,0,0,?,'session_log',0,NULL,'s1'),
('session:msg-b','claude','p1','claude-opus-5-5',500,0,0,0,?,'session_log',0,NULL,'s2')`, when.Unix(), when.Unix())
	contents := goldenRead(t, src)
	backup := filepath.Join(root, "copied.db")
	if err := os.WriteFile(backup, contents, 0600); err != nil {
		t.Fatal(err)
	}
	h := portCCSCoverageHistory(t, root)
	i := ccsimport.NewImporterWithClock(h, func() time.Time { return when.Add(time.Hour) })
	var generation uint64
	var run int64
	for step, p := range []string{src, src, backup} {
		preview := portCCSCoveragePreview(t, i, root, p)
		commit := portCCSCoverageCommit(t, i, preview, history.KeepExisting)
		if step == 0 {
			generation = commit.GenerationAfter
			if preview.WouldInsert != 2 || commit.RequestsInserted != 2 || commit.NetNewTokens.Input.String() != "600" {
				t.Fatalf("first import did not contribute exactly two rows: %+v / %+v", preview, commit)
			}
		} else if preview.WouldInsert != 0 || preview.WouldUnchanged != 2 || commit.RequestsInserted != 0 || commit.RequestsUnchanged != 2 || !commit.NetNewTokens.Total().IsZero() || commit.GenerationAfter != generation {
			t.Fatalf("logical source replay from %s changed facts or generation: %+v / %+v", p, preview, commit)
		}
		if commit.RunID <= run || !bytes.Equal(contents, goldenRead(t, p)) {
			t.Fatalf("audit has no separate run ID or frozen source changed: run=%d last=%d", commit.RunID, run)
		}
		run = commit.RunID
	}
	opts := portCCSFeeOptions(root)
	opts.SourcePlans = []report.SourcePlan{}
	s := portService(t)
	v := portCCSFeeView(t, s, opts)
	defer s.Release(v.QueryID)
	if v.Totals.Requests != 2 || v.Totals.Tokens.Input.String() != "600" {
		t.Fatalf("same/copied database changed the persisted usage: %+v", v.Totals)
	}
}

func TestPortCCSImportSkipsOtherAppSemanticsAndKeepsAnthropicBuckets(t *testing.T) {
	for _, multi := range []bool{false, true} {
		t.Run(fmt.Sprintf("semantics_variants=%t", multi), func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			var rollups []portCCSFeeRow
			in, read, write := 100, 5000, 0
			if multi {
				in, read, write = 500, 300, 200
			} else {
				rollups = []portCCSFeeRow{{portFeeDay20, portCoverageOpus, "", 12, 1000, 40}}
			}
			src := portNewCCSFeeSource(t, root, rollups)
			when := portRollupStamp(t, portFeeDay21+"T02:00:00Z")
			portCCSFixtureUpdate(t, src, `INSERT INTO proxy_request_logs VALUES('session:msg-1','claude','p1','claude-opus-5-5',?,0,?,?,?,'session_log',0,NULL)`, in, read, write, when.Unix())
			wantApps := []ccsimport.UnsupportedApp{{App: "codex", Count: 1}, {App: "gemini", Count: 1}}
			if multi {
				for _, sem := range []int{0, 1, 2} {
					portCCSFixtureUpdate(t, src, `INSERT INTO proxy_request_logs VALUES(?,'codex','p1','gpt-5.6-sol',1000,40,600,20,?,'proxy',?,NULL)`, fmt.Sprintf("codex-%d", sem), when.Unix(), sem)
				}
				wantApps = []ccsimport.UnsupportedApp{{App: "codex", Count: 3}}
			} else {
				portInsertCCSCoverageRequest(t, src, "codex-0", "codex", "gpt-5.6-sol", when, 1000)
				portInsertCCSCoverageRequest(t, src, "gemini-0", "gemini", "gemini-test", when, 200)
			}
			h := portCCSCoverageHistory(t, root)
			i := ccsimport.NewImporterWithClock(h, func() time.Time { return when.Add(time.Hour) })
			p := portCCSCoveragePreview(t, i, root, src)
			other := uint64(2)
			if multi {
				other = 3
			}
			if p.RequestsTotal != other+1 || p.RequestsSkippedOtherApp != other || p.RequestsImportable != 1 || p.RecordsWithoutProject != 1 || p.WouldInsert != 1 ||
				!reflect.DeepEqual(p.UnsupportedApps, wantApps) || p.RollupsNew != uint64(len(rollups)) {
				t.Fatalf("raw scope or normalized audit changed: %+v", p)
			}
			committed := portCCSCoverageCommit(t, i, p, history.KeepExisting)
			usage := committed.NetNewTokens
			if committed.RequestsInserted != 1 || committed.RollupsSnapshotted != uint64(len(rollups)) || usage.Input.String() != fmt.Sprint(in) ||
				usage.CacheRead.String() != fmt.Sprint(read) || usage.CacheWrite.String() != fmt.Sprint(write) {
				t.Fatalf("Claude fresh input or cache buckets were reinterpreted using other providers' semantics: %+v", committed)
			}
		})
	}
}

func TestPortCCSImportRejectsInvalidRowsAndCapsStagingBeforeWrites(t *testing.T) {
	for _, capStage := range []bool{false, true} {
		t.Run(fmt.Sprintf("cap_stage=%t", capStage), func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			src := portNewCCSFeeSource(t, root, nil)
			when := portRollupStamp(t, portFeeDay20+"T02:00:00Z")
			if capStage {
				for n := range 6 {
					portInsertCCSCoverageRequest(t, src, fmt.Sprintf("r%d", n), "claude", portCoverageOpus, when, 3)
				}
			} else {
				portCCSFixtureUpdate(t, src, `INSERT INTO proxy_request_logs VALUES
('ok-1','claude','p1','claude-opus-5-5',10,1,0,0,?,'proxy',0,NULL),
('bad-negative','claude','p1','claude-opus-5-5',-5,1,0,0,?,'proxy',0,NULL),
('bad-time','claude','p1','claude-opus-5-5',10,1,0,0,0,'proxy',0,NULL),
('bad-semantics','claude','p1','claude-opus-5-5',10,1,0,0,?,'proxy',9,NULL)`, when.Unix(), when.Unix(), when.Unix())
			}
			h := portCCSCoverageHistory(t, root)
			i := ccsimport.NewImporterWithClock(h, func() time.Time { return when })
			before := goldenRead(t, src)
			if capStage {
				p, err := i.Preview(t.Context(), src, ccsimport.PreviewOptions{AcceptanceRoot: root, MaxSourceBytes: 2 << 20, SourceDayTimezone: "UTC", MaxStagedRows: 3})
				if err == nil || !strings.Contains(err.Error(), "暂存上限") || p.PlanID != "" {
					t.Fatalf("staging cap not rejected during read: %+v %v", p, err)
				}
				p = portCCSCoveragePreview(t, i, root, src)
				if p.RequestsImportable != 6 || !i.Discard(p.PlanID) {
					t.Fatalf("call-local limit poisoned next caller or failed to discard staged plan: %+v", p)
				}
				if n, err := h.EventCountOf(t.Context(), model.ClaudeCode); err != nil || n != 0 {
					t.Fatalf("staging/discard is not read-only: %d %v", n, err)
				}
				if gen, err := h.Generation(t.Context()); err != nil || gen != 0 {
					t.Fatalf("failed stage/discard mutated generation: %d %v", gen, err)
				}
			} else {
				p := portCCSCoveragePreview(t, i, root, src)
				if p.RequestsImportable != 1 || p.RequestsRejected != 3 || len(p.RejectedReasons) != 3 {
					t.Fatalf("bad rows not classified and retained valid peer: %+v", p)
				}
				commit := portCCSCoverageCommit(t, i, p, history.KeepExisting)
				if n, err := h.EventCountOf(t.Context(), model.ClaudeCode); err != nil || n != 1 || commit.RequestsInserted != 1 || commit.NetNewTokens.Input.String() != "10" {
					t.Fatalf("exact valid peer not persisted once: %+v / %d %v", commit, n, err)
				}
			}
			if !bytes.Equal(before, goldenRead(t, src)) {
				t.Fatal("CCS source fixture mutated during staged import")
			}
		})
	}
}

func TestPortCCSImportRequiresExplicitPolicyForChangedBackupAndValidSchema(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	when := portRollupStamp(t, portFeeDay20+"T02:00:00Z")
	h := portCCSCoverageHistory(t, root)
	i := ccsimport.NewImporterWithClock(h, func() time.Time { return when })
	const day, key = "2026-05-08", "mimo-v2.5-pro"
	old := portNewCCSFeeSource(t, root, []portCCSFeeRow{{day, key, "", 10, 1000, 100}})
	first := portCCSCoverageCommit(t, i, portCCSCoveragePreview(t, i, root, old), history.KeepExisting)
	if first.RollupsSnapshotted != 1 {
		t.Fatalf("seed snapshot: %+v", first)
	}
	other := filepath.Join(root, "backup")
	if err := os.Mkdir(other, 0700); err != nil {
		t.Fatal(err)
	}
	changed := portNewCCSFeeSource(t, other, []portCCSFeeRow{{day, key, "", 3, 300, 30}})
	preview := portCCSCoveragePreview(t, i, root, changed)
	if preview.RollupsConflicting != 1 || preview.RollupsNew != 0 {
		t.Fatalf("new path without verifiable authority must be an in-place conflict: %+v", preview)
	}
	result := portCCSCoverageCommit(t, i, preview, history.KeepExisting)
	rows, err := h.DailyRollups(t.Context(), nil)
	if err != nil || len(rows) != 1 || rows[0].RequestCount != 10 || rows[0].Tokens.Input != 1000 ||
		result.RollupsConflicted != 1 || result.RollupsSnapshotted != 0 || result.GenerationAfter != first.GenerationAfter {
		t.Fatalf("keep-existing backup import overwrote or duplicated the saved snapshot: %+v / %+v / %v", rows, result, err)
	}
	result = portCCSCoverageCommit(t, i, portCCSCoveragePreview(t, i, root, changed), history.TakeSource)
	rows, err = h.DailyRollups(t.Context(), nil)
	if err != nil || len(rows) != 1 || rows[0].RequestCount != 3 || rows[0].Tokens.Input != 300 || rows[0].Tokens.Output != 30 || result.RollupsSnapshotted != 1 {
		t.Fatalf("explicit take-source must replace one row: %+v / %+v / %v", rows, result, err)
	}

	missing := filepath.Join(root, "missing.db")
	portCCSFixtureUpdate(t, missing, `CREATE TABLE proxy_request_logs (request_id TEXT, app_type TEXT, model TEXT, created_at INTEGER)`)
	fixtureOpts := ccsimport.PreviewOptions{AcceptanceRoot: root, MaxSourceBytes: 2 << 20, SourceDayTimezone: "Asia/Shanghai"}
	if p, err := i.Preview(t.Context(), missing, fixtureOpts); err == nil || !strings.Contains(err.Error(), "usage_daily_rollups") || p.PlanID != "" {
		t.Fatalf("missing required table not reported: %+v %v", p, err)
	}
	minimal := filepath.Join(root, "minimal.db")
	const minimalSQL = `CREATE TABLE proxy_request_logs (request_id TEXT PRIMARY KEY, app_type TEXT NOT NULL, model TEXT NOT NULL,
input_tokens INTEGER NOT NULL,output_tokens INTEGER NOT NULL,cache_read_tokens INTEGER NOT NULL,cache_creation_tokens INTEGER NOT NULL,
created_at INTEGER NOT NULL,data_source TEXT NOT NULL,input_token_semantics INTEGER NOT NULL);
CREATE TABLE usage_daily_rollups(date TEXT NOT NULL,app_type TEXT NOT NULL,provider_id TEXT NOT NULL,model TEXT NOT NULL,
request_count INTEGER NOT NULL,input_tokens INTEGER NOT NULL,output_tokens INTEGER NOT NULL,cache_read_tokens INTEGER NOT NULL,
cache_creation_tokens INTEGER NOT NULL,input_token_semantics INTEGER NOT NULL);`
	portCCSFixtureUpdate(t, minimal, minimalSQL)
	p := portCCSCoveragePreview(t, i, root, minimal)
	if p.RequestsTotal != 0 || p.RollupsTotal != 0 || !i.Discard(p.PlanID) {
		t.Fatalf("valid minimal schema cannot require optional columns: %+v", p)
	}
}
