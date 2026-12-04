package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestPortSnapshotLegacyDiskCursorRefusesLiveContinuationButRemainsDisplayable(t *testing.T) {
	ctx := context.Background()
	root := testutil.RecycledTempDir(t)
	datadir := filepath.Join(root, "data")
	cachePath := report.ViewCachePath(datadir)
	oldCursor := `{"ts":"2026-07-17T16:00:00Z","rid":"","seq":0}`
	payload := json.RawMessage(`{"version":1,"cursor":` + oldCursor + `,"visible_exact_usd":"0.1234567890123456789"}`)
	if err := report.SaveViewCache(cachePath, payload); err != nil {
		t.Fatal(err)
	}
	raw, err := report.LoadViewCache(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	var disk struct {
		Cursor          json.RawMessage `json:"cursor"`
		VisibleExactUSD string          `json:"visible_exact_usd"`
	}
	if err := json.Unmarshal(raw, &disk); err != nil || disk.VisibleExactUSD != "0.1234567890123456789" {
		t.Fatalf("opaque old view cannot still be displayed: %s / %v", raw, err)
	}
	source := filepath.Join(root, "sessions")
	portSnapshotLog(t, filepath.Join(source, "rollout-snapshot.jsonl"), []uint64{10, 20, 30})
	service := portService(t)
	opts := portReportOptions(datadir, []report.SourcePlan{{Agent: model.Codex, Root: source}})
	handle, err := service.QueryBegin(ctx, opts, true)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Release(handle.QueryID)
	before := string(disk.Cursor)
	if _, err = service.QueryEvents(ctx, handle.QueryID, query.EventFilter{Before: &before}); err == nil ||
		(!errors.Is(err, query.ErrQueryExpired) && !strings.Contains(err.Error(), "游标格式非法")) {
		t.Fatalf("an opaque disk v1 cursor incorrectly resumed a live query: %v", err)
	}
	p, err := service.QueryEvents(ctx, handle.QueryID, query.EventFilter{})
	if err != nil || p.Total != 3 || len(p.Rows) != 3 {
		t.Fatalf("fresh paging could not restart after rejecting disk cursor: %+v / %v", p, err)
	}
}

func TestPortSnapshotSameTimestampRowsStayFrozenAcrossSourceReplacementAndReload(t *testing.T) {
	ctx := context.Background()
	root := testutil.RecycledTempDir(t)
	source := filepath.Join(root, "sessions")
	path := filepath.Join(source, "rollout-snapshot.jsonl")
	portSnapshotLog(t, path, []uint64{10, 20, 30})
	s := portService(t)
	opts := portReportOptions(filepath.Join(root, "data"), []report.SourcePlan{{Agent: model.Codex, Root: source}})
	old, err := s.QueryBegin(ctx, opts, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Release(old.QueryID)
	visit := func(h query.QueryHandle, want []string) {
		t.Helper()
		one := 1
		var read []string
		filter := query.EventFilter{Limit: &one}
		for range len(want) + 1 {
			page, err := s.QueryEvents(ctx, h.QueryID, filter)
			if err != nil || page.Total != uint64(len(want)) || page.QueryID != h.QueryID || page.PricingRevision != h.PricingRevision {
				t.Fatalf("page drifted from exact snapshot: %+v / %v", page, err)
			}
			if len(page.Rows) == 0 {
				break
			}
			read = append(read, page.Rows[0].Input.String())
			filter.Before = &page.Rows[0].Cursor
		}
		if !slices.Equal(read, want) {
			t.Fatalf("same-time seq provided %v, want %v", read, want)
		}
	}
	visit(old, []string{"10", "20", "30"})
	portSnapshotLog(t, path, []uint64{10, 200001, 30})
	visit(old, []string{"10", "20", "30"})
	fresh, err := s.QueryBegin(ctx, opts, true)
	if err != nil || fresh.QueryID == old.QueryID {
		t.Fatalf("new source generation did not create a new session: %+v / %v", fresh, err)
	}
	defer s.Release(fresh.QueryID)
	visit(fresh, []string{"10", "20", "30", "200001"})
	head, err := s.QuerySummary(ctx, fresh.QueryID)
	if err != nil || head.Totals.Requests != 4 || head.QueryID != fresh.QueryID || head.PricingRevision != fresh.PricingRevision {
		t.Fatalf("summary did not share the current detail query context: %+v / %v", head, err)
	}
}

func TestPortSnapshotExternalPriceRevisionRereadOnlyForNewSessions(t *testing.T) {
	ctx := context.Background()
	root := testutil.RecycledTempDir(t)
	source, data := filepath.Join(root, "sessions"), filepath.Join(root, "data")
	portSnapshotLog(t, filepath.Join(source, "rollout-snapshot.jsonl"), []uint64{10, 20, 30})
	price := filepath.Join(data, "pricing.toml")
	portWrite(t, price, "[[model]]\nprefix = \"gpt-5.6-sol\"\ninput = 2.0\noutput = 2.0\n")
	s := portService(t)
	opts := portReportOptions(data, []report.SourcePlan{{Agent: model.Codex, Root: source}})
	old, err := s.QueryBegin(ctx, opts, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Release(old.QueryID)
	check := func(h query.QueryHandle, wantFirst, wantTotal string) {
		t.Helper()
		p, err := s.QueryEvents(ctx, h.QueryID, query.EventFilter{})
		if err != nil || p.Total != 3 || len(p.Rows) != 3 || p.PricingRevision != h.PricingRevision ||
			p.Rows[0].CostUSD == nil || p.Rows[0].CostUSD.String() != wantFirst {
			t.Fatalf("page did not use its own frozen exact price revision: %+v / %v", p, err)
		}
		r, err := s.QuerySummary(ctx, h.QueryID)
		if err != nil || r.Totals.TotalCostUSD == nil || r.Totals.TotalCostUSD.String() != wantTotal ||
			r.PricingRevision != h.PricingRevision {
			t.Fatalf("summary did not match requested exact frozen pricing: %+v / %v", r, err)
		}
	}
	check(old, "0.00002", "0.00012")
	portWrite(t, price, "[[model]]\nprefix = \"gpt-5.6-sol\"\ninput = 4.0\noutput = 4.0\n")
	check(old, "0.00002", "0.00012")
	fresh, err := s.QueryBegin(ctx, opts, true)
	if err != nil || fresh.PricingRevision == old.PricingRevision {
		t.Fatalf("new session did not adopt the changed price file revision: %+v / %v", fresh, err)
	}
	defer s.Release(fresh.QueryID)
	check(fresh, "0.00004", "0.00024")
}

func portSnapshotLog(t *testing.T, path string, amounts []uint64) {
	t.Helper()
	at := time.Date(2026, 7, 17, 16, 0, 0, 0, time.UTC)
	lines := codexPortStart(at, "same-session", "gpt-5.6-sol")
	for _, count := range amounts {
		usage := codexPortUsage{input: count, total: count}
		lines = append(lines, codexPortCount(at, usage, usage))
	}
	portWrite(t, path, string(codexPortJSONL(t, lines)))
}
