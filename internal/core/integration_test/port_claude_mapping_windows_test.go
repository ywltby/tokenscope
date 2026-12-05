//go:build windows

package integration_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/source/claude"
	"github.com/ywltby/tokenscope/internal/testutil"
	"golang.org/x/sys/windows"
)

func TestPortClaudeMappingRecoversSharingViolationWithoutMetadataChange(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, "claude.json")
	portWrite(t, path, `{"projects":{"C:\\work\\alpha":{}}}`)
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	// Opening for read/write without writing also denies backup-style reads
	// in the Windows Git hook process.
	h, err := windows.CreateFile(ptr, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, probeErr := os.ReadFile(path)
	broken := claude.LoadCachedProjectMapping(path)
	if err := windows.CloseHandle(h); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(probeErr, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("synthetic Claude configuration hold is not exclusive: %v", probeErr)
	}
	if broken.State() != claude.MappingUnusable {
		t.Fatalf("exclusive Windows reader did not block mapping: %v", broken.State())
	}
	recovered := claude.LoadCachedProjectMapping(path)
	if got, ok := recovered.Resolve("C--work-alpha"); !ok || got != "C:/work/alpha" || recovered.State() != claude.MappingLoaded {
		t.Fatalf("unchanged mapping did not recover: %s %s %v", recovered.State(), got, ok)
	}
	if after, err := os.Stat(path); err != nil || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("synthetic config changed while recovering %v -> %v %v", before, after, err)
	}
}

func TestPortClaudeMappingChangesUpdateNextQueryAndPreserveFrozenResult(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	sources := filepath.Join(root, "sources")
	path := filepath.Join(root, "claude.json")
	portWrite(t, filepath.Join(sources, "C--work-alpha", "s.jsonl"), `{"type":"assistant","sessionId":"s","timestamp":"2026-07-11T10:00:00Z","message":{"id":"m1","model":"claude-sonnet-4-5","usage":{"input_tokens":10,"output_tokens":2}}}`)
	portWrite(t, path, `{"projects":{"C:\\work\\alpha":{}}}`)
	s := portService(t)
	o := portReportOptions(filepath.Join(root, "owned"), []report.SourcePlan{{Agent: model.ClaudeCode, Root: sources, ClaudeMapping: path}})
	o.By = aggregate.ByProject
	ctx := t.Context()
	first, err := s.QueryBegin(ctx, o, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Release(first.QueryID)
	assertKey := func(id, want string) {
		t.Helper()
		got, err := s.QuerySummary(ctx, id)
		if err != nil || got.Totals.Requests != 1 || got.Totals.Tokens.Input.String() != "10" || len(got.Groups) != 2 || got.Groups[0].Key != want {
			t.Fatalf("expected %q, got %+v %v", want, got, err)
		}
	}
	assertKey(first.QueryID, "C:/work/alpha")
	portWrite(t, path, `{"projects":{"D:\\elsewhere\\x":{},"E:\\another\\y":{}}}`)
	assertKey(first.QueryID, "C:/work/alpha")
	second, err := s.QueryBegin(ctx, o, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Release(second.QueryID)
	assertKey(second.QueryID, "C--work-alpha")
	assertKey(first.QueryID, "C:/work/alpha")
	// A distinct custom root with no explicitly injected config remains a
	// slug and never reads the real home mapping.
	o.DataDir = filepath.Join(root, "unmapped-owned")
	o.SourcePlans = []report.SourcePlan{{Agent: model.ClaudeCode, Root: sources}}
	third, err := s.QueryBegin(ctx, o, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Release(third.QueryID)
	assertKey(third.QueryID, "C--work-alpha")
}
