package integration_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestPortImportReviewLargeDetailWithDailyRollupsAndReadOnlyAccounting(t *testing.T) {
	const n = 5000
	p, db := portQuotaDB(t, n, false)
	dir := filepath.Dir(p)
	path := portActualCCS(t, dir,
		portOverlapDaily("2026-06-01", "_claude_session", "claude-opus-5-5", "", 2, 10, 1),
		portOverlapDaily("2026-06-02", "_claude_session", "claude-opus-5-5", "", 2, 10, 1),
		portOverlapDaily("2026-06-03", "_claude_session", "claude-opus-5-5", "", 2, 10, 1),
	)
	im, _ := portOverlapImporter(t, dir)
	roll := portOverlapPreview(t, im, path, "Asia/Shanghai")
	if got := portOverlapCommit(t, im, roll); got.RollupsSnapshotted != 3 {
		t.Fatalf("rollup seed not stored: %+v", got)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	s := portService(t)
	o := portReportOptions(dir, []report.SourcePlan{})
	o.By = aggregate.ByDay
	for _, zone := range []string{"UTC", "Asia/Shanghai"} {
		o.Timezone = &zone
		h, err := s.QueryBegin(ctx, o, true)
		if err != nil {
			t.Fatal(err)
		}
		summary, err := s.QuerySummary(ctx, h.QueryID)
		if err != nil {
			t.Fatal(err)
		}
		limit := 1
		page, err := s.QueryEvents(ctx, h.QueryID, query.EventFilter{Limit: &limit})
		wantRequests, wantRows := uint64(n), uint64(n)
		if zone == "Asia/Shanghai" {
			wantRequests += 6
			wantRows += 3
		}
		if err != nil || summary.Totals.Requests != wantRequests || page.Total != wantRows || len(page.Rows) != 1 {
			t.Fatalf("bounded mixed summary/paging zone=%s requests=%d rows=%d len=%d, error=%v", zone, summary.Totals.Requests, page.Total, len(page.Rows), err)
		}
		s.Release(h.QueryID)
	}
	// A single-row page must not materialize or charge the rest of the session a
	// second time. This is independent of the process-wide HeapAlloc sampling.
	pageCtx, cancelPage := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancelPage()
	m := query.NewManager(query.Config{})
	defer m.Close()
	h, err := m.Begin(pageCtx, portQueryBudgetPrepare(t, db, pricing.New(), timeutil.QueryRangeOptions{}, 0))
	if err != nil {
		t.Fatal(err)
	}
	before := m.RetainedBytes()
	limit := 1
	page, err := m.Events(pageCtx, h.QueryID, query.EventFilter{Limit: &limit})
	if err != nil || page.Total != n || len(page.Rows) != 1 || before <= 0 || m.RetainedBytes() != before {
		t.Fatalf("one page changed retained charge %d→%d, total %d, selected %d, error=%v", before, m.RetainedBytes(), page.Total, len(page.Rows), err)
	}
}

func TestPortImportReviewDistinctAndReplayedRequestUnionIdentityMatrix(t *testing.T) {
	ctx := t.Context()
	t.Run("distinct_same_buckets", func(t *testing.T) {
		dir := testutil.RecycledTempDir(t)
		data, logs := filepath.Join(dir, "owned"), filepath.Join(dir, "claude")
		at := time.Date(2026, 7, 17, 15, 0, 0, 0, time.UTC)
		for i, sess := range []string{"sess-A", "sess-B"} {
			portWrite(t, filepath.Join(logs, "projects", "p", fmt.Sprintf("%d.jsonl", i)), portReviewClaudeLine(sess, fmt.Sprintf("msg-%d", i), at.Format(time.RFC3339), "claude-opus-5-5", 100, 30))
		}
		s := portService(t)
		o := portReportOptions(data, []report.SourcePlan{{Agent: "claude-code", Root: logs}})
		r := portPinnedGroupView(t, s, o, aggregate.ByDay)
		if r.Totals.Requests != 2 {
			t.Fatalf("distinct callers with same buckets collapsed: %+v", r)
		}
		path := portActualCCS(t, dir,
			portOverlapSession("session:msg-0", "claude", "claude-opus-5-5", "session_log", "sess-A", at, 100, 30),
			portOverlapSession("session:msg-1", "claude", "claude-opus-5-5", "session_log", "sess-B", at, 100, 30),
		)
		im, db := portOverlapImporter(t, data)
		preview := portOverlapPreview(t, im, path, "UTC")
		if preview.WouldOverlap != 0 || preview.WouldInsert != 0 {
			t.Fatalf("identity witnesses did not distinguish two requests: %+v", preview)
		}
		w := portOverlapCommit(t, im, preview)
		if count, err := portOverlapFactCount(ctx, db); err != nil || count != 2 || w.RequestsInserted != 0 || w.RequestsConflicted+w.RequestsUnchanged != 2 {
			t.Fatalf("CCS modified exact two-request union: count=%d / %+v / %v", count, w, err)
		}
	})
	t.Run("single_log_streaming_terminal", func(t *testing.T) {
		dir := testutil.RecycledTempDir(t)
		data, logs := filepath.Join(dir, "owned"), filepath.Join(dir, "claude")
		a := portReviewClaudeLine("s1", "m1", "2026-07-17T15:00:00Z", "claude-opus-5-5", 100, 10)
		b := portReviewClaudeLine("s1", "m1", "2026-07-17T15:00:05Z", "claude-opus-5-5", 100, 30)
		portWrite(t, filepath.Join(logs, "projects", "p", "s1.jsonl"), a+b)
		s := portService(t)
		o := portReportOptions(data, []report.SourcePlan{{Agent: "claude-code", Root: logs}})
		portReviewOneEvent(t, s, o, "100", "30", "2026-07-17T15:00:05Z")
	})
	t.Run("two_historical_codex_origins_one_fact", func(t *testing.T) {
		dir := testutil.RecycledTempDir(t)
		_, db := portOverlapImporter(t, filepath.Join(dir, "owned"))
		stamp := time.Date(2026, 7, 17, 15, 0, 0, 0, time.UTC)
		session := "sess-1"
		a := history.EventAlias{App: "codex", Scheme: "codex-usage", Value: "sess-1|gpt-5.6-sol|100|30|0|0"}
		write := func(id string) history.EventWrite {
			k := "ccs|codex|proxy|" + id
			return history.EventWrite{EventKey: k, App: "codex", TS: stamp, ObservedAt: stamp, ModelRaw: "gpt-5.6-sol", ModelIdentity: "gpt56sol", SessionID: &session,
				Tokens: portTokens(100, 30, 0, 0), Precedence: history.CcsImport, Aliases: []history.EventAlias{a}, Origins: []history.EventOrigin{{Kind: "ccs_request", Key: k, App: "codex", ParserRevision: 3, TSPrecisionSeconds: true}}}
		}
		out, err := db.WriteCollected(ctx, []history.EventWrite{write("px-1"), write("px-2")}, nil)
		if err != nil || out.Inserted != 1 || out.OriginsAdded != 2 || out.InsertedTokens.Total().String() != "130" {
			t.Fatalf("two proven origin witnesses of one historical fact changed count or volume: %+v / %v", out, err)
		}
	})
}
