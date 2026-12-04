package integration_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/testutil"
	"golang.org/x/sys/windows"
)

func TestPortLockedSourceFailureNeverRegistersSuccess(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	source, data := filepath.Join(root, "codex"), filepath.Join(root, "owned")
	file := filepath.Join(source, "2026", "07", "rollout-log.jsonl")
	portWrite(t, file, portCodexFixture("blocked", "synthetic", "2026-07-17T15:00:00Z", root, 100, 10, 0, 0))
	utf16, err := windows.UTF16PtrFromString(file)
	if err != nil {
		t.Fatal(err)
	}
	// Request write access without writing any bytes. Under Git's Windows
	// shell, Go's BACKUP_SEMANTICS read can bypass a read-only hold.
	hold, err := windows.CreateFile(utf16, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if hold != 0 {
			_ = windows.CloseHandle(hold)
		}
	}()
	if _, err := os.ReadFile(file); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("synthetic Codex hold is not exclusive: %v", err)
	}
	s := portService(t)
	opts := portReportOptions(data, []report.SourcePlan{{Agent: model.Codex, Root: source}})
	ctx := context.Background()
	blocked, err := s.Summary(ctx, opts)
	if err != nil || blocked.Totals.Requests != 0 || len(blocked.Sources) != 1 ||
		blocked.Sources[0].Stats.IOErrors == 0 || !strings.Contains(strings.Join(blocked.Warnings, " "), "读取失败") {
		t.Fatalf("locked source escaped error handling: %+v %v", blocked, err)
	}
	s.Release(blocked.QueryID)
	stats, err := s.CacheStats(ctx, opts)
	if err != nil || stats.Files != 0 {
		t.Fatalf("failed read recorded as success: %+v %v", stats, err)
	}
	if err := windows.CloseHandle(hold); err != nil {
		t.Fatal(err)
	}
	hold = 0
	recovered, err := s.Summary(ctx, opts)
	if err != nil || recovered.Totals.Requests != 1 {
		t.Fatalf("released file not recovered: %+v %v", recovered, err)
	}
	s.Release(recovered.QueryID)
	stats, err = s.CacheStats(ctx, opts)
	if err != nil || stats.Files != 1 {
		t.Fatalf("recovered file remained unregistered: %+v %v", stats, err)
	}
}
