//go:build windows

package integration_test

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/source/codebuddy"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestCodeBuddyCLIReplayDoesNotRebuildEachProofPerOrigin(t *testing.T) {
	const n = 1024
	root := testutil.RecycledTempDir(t)
	projects, data := filepath.Join(root, "projects"), filepath.Join(root, "owned")
	file := filepath.Join(projects, "d", "s.jsonl")
	var log strings.Builder
	for i := 0; i < n; i++ {
		x := 100 + i
		fmt.Fprintf(&log, "{\"type\":\"function_call\",\"sessionId\":\"s\",\"id\":\"r\",\"timestamp\":1784303999000,\"cwd\":\"C:/real-project\",\"providerData\":{\"messageId\":\"m\",\"stepSeq\":0,\"model\":\"known\",\"usage\":{\"inputTokens\":%d,\"outputTokens\":%d}}}\n", x, 9500-x)
	}
	body := log.String()
	portWrite(t, file, body)
	portWrite(t, filepath.Join(data, "pricing-modelsdev.json"),
		"{\"v\":2,\"synced_at\":\"t\",\"entries\":[{\"id\":\"known\",\"input\":1,\"output\":2}]}")

	parsed, err := codebuddy.Parse(strings.NewReader(body), file, projects)
	if err != nil || len(parsed.Events) != n {
		t.Fatalf("expected %d distinct native observations, got %d / %v", n, len(parsed.Events), err)
	}
	var key string
	var want model.TokenCounts
	for _, e := range parsed.Events {
		if candidate := e.NativeSourceKey(); candidate > key {
			key, want = candidate, e.TokenCounts()
		}
	}
	s := portService(t)
	opts := portReportOptions(data, []report.SourcePlan{{Agent: model.CodeBuddyCLI, Root: projects}})
	opts.AcceptanceRoot = root
	measure := func(label string) (allocated uint64) {
		t.Helper()
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		began := time.Now()
		report := codeBuddySummary(t, s, opts, true)
		elapsed := time.Since(began)
		runtime.ReadMemStats(&after)
		allocated = after.TotalAlloc - before.TotalAlloc
		t.Logf("%s: %d rows, %d KiB, %s, %.1f MiB allocated", label, n, len(body)/1024, elapsed, float64(allocated)/(1<<20))
		summary := report.Totals
		if summary.Requests != 1 || summary.Tokens.Total().String() != "9500" ||
			summary.Tokens.Input.String() != strconv.FormatUint(want.Input, 10) || summary.Tokens.Output.String() != strconv.FormatUint(want.Output, 10) {
			t.Fatalf("expected one deterministic request, got %+v", summary)
		}
		page, err := s.QueryEvents(t.Context(), report.QueryID, query.EventFilter{})
		if err != nil || len(page.Rows) != 1 || page.Rows[0].Project != "C:/real-project" ||
			page.Rows[0].Input.String() != summary.Tokens.Input.String() || page.Rows[0].Output.String() != summary.Tokens.Output.String() ||
			page.Rows[0].CostUSD == nil || page.Rows[0].CostUSD.String() != summary.CostUSD.String() {
			t.Fatalf("paged request disagrees with summary: %+v / %v", page, err)
		}
		s.Release(report.QueryID)
		db, err := sqliteengine.OpenReadOnly(filepath.Join(data, "history.db"), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var count int
		var anchor string
		err = db.QueryRowContext(t.Context(), "SELECT event_key, (SELECT count(*) FROM event_origins WHERE event_id = usage_events.id) FROM usage_events").Scan(&anchor, &count)
		if err != nil || count != n || anchor != key {
			t.Fatalf("source evidence or deterministic anchor did not survive: got %d / %s / %v", count, anchor, err)
		}
		return allocated
	}

	measure("first collection")
	portWrite(t, file, body+"{\"type\":\"message\",\"role\":\"user\"}\n")
	// This covers parsing and writing, not just the hash loop. Keep a wide
	// allocation budget so the test does not depend on host timing or GC.
	const replayAllocationBudget = 64 << 20
	if allocated := measure("replay after append"); allocated > replayAllocationBudget {
		t.Errorf("replaying one file allocated %.1f MiB; limit %d MiB", float64(allocated)/(1<<20), replayAllocationBudget/(1<<20))
	}
}
