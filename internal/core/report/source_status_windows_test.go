//go:build windows

package report

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestReportSourceStatusRealJunctionAndHealthySibling(t *testing.T) {
	temp := testutil.RecycledTempDir(t)
	metadata := discovery.ContextForHome(filepath.Join(temp, "synthetic-home"), discovery.StartupEnv{})
	emptyRoot, agRoot, claudeRoot := filepath.Join(temp, "0-empty"), filepath.Join(temp, "ag"), filepath.Join(temp, "claude")
	for _, dir := range []string{emptyRoot, claudeRoot} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	makeTranscript := func(profile string) string {
		t.Helper()
		session := filepath.Join(profile, "brain", "synthetic-session")
		logs := filepath.Join(session, ".system_generated", "logs")
		if err := os.MkdirAll(logs, 0o700); err != nil {
			t.Fatal(err)
		}
		// A discovery-only status round must not require parseable usage.
		if err := os.WriteFile(filepath.Join(logs, "transcript.jsonl"), []byte("intentionally not JSONL"), 0o600); err != nil {
			t.Fatal(err)
		}
		return session
	}
	target := makeTranscript(agRoot)
	manualRoots := func(paths ...string) *settings.SourceConfig {
		cfg := &settings.SourceConfig{Enabled: true}
		for _, path := range paths {
			cfg.AdditionalPaths = append(cfg.AdditionalPaths, settings.AdditionalSourcePath{Path: path, Enabled: true})
		}
		return cfg
	}
	cfg := settings.Default()
	cfg.Sources.AntigravityCLI = manualRoots(emptyRoot, agRoot)
	cfg.Sources.Claude = manualRoots(claudeRoot)
	report := func() []SourceStatus {
		t.Helper()
		got, err := SourceStatuses(context.Background(), SummaryOptions{Settings: cfg, Discovery: &metadata})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	verify := func(status SourceStatus, state, dir string, files uint64, faults ...SourceFault) {
		t.Helper()
		if status.State != state || status.Dir != dir || status.Files != files || !status.Exists ||
			!slices.Equal(status.Diagnostics, faults) {
			t.Fatalf("%s state=%+v, want %s dir=%q files=%d diagnostics=%+v", status.Agent, status, state, dir, files, faults)
		}
	}
	before := report()
	verify(statusFind(t, before, model.AntigravityCLI), "ready", agRoot, 1)
	verify(statusFind(t, before, model.ClaudeCode), "empty", claudeRoot, 0)

	junction := filepath.Join(claudeRoot, "shared-session")
	cmd := exec.Command("pwsh", "-NoProfile", "-NonInteractive", "-Command",
		"New-Item -ItemType Junction -Path $env:TOKENSCOPE_TEST_STATUS_JUNCTION -Target $env:TOKENSCOPE_TEST_STATUS_TARGET -ErrorAction Stop | Out-Null")
	cmd.Env = append(os.Environ(), "TOKENSCOPE_TEST_STATUS_JUNCTION="+junction, "TOKENSCOPE_TEST_STATUS_TARGET="+target)
	if result, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create isolated test junction: %v\n%s", err, result)
	}
	conflicting := report()
	agFault, clFault := SourceFault{Kind: FaultFileConflict, Path: agRoot}, SourceFault{Kind: FaultFileConflict, Path: claudeRoot}
	verify(statusFind(t, conflicting, model.AntigravityCLI), "conflict", agRoot, 0, agFault)
	verify(statusFind(t, conflicting, model.ClaudeCode), "conflict", claudeRoot, 0, clFault)
	svc := NewService(ServiceConfig{})
	defer svc.Close()
	summary, err := svc.Summary(t.Context(), SummaryOptions{DataDir: filepath.Join(temp, "data"), Settings: cfg, Discovery: &metadata})
	if err != nil {
		t.Fatal(err)
	}
	svc.Release(summary.QueryID)
	assertSharedWarningOwners(t, summary, "文件归属冲突", model.ClaudeCode, model.AntigravityCLI)

	healthy := filepath.Join(temp, "healthy")
	makeTranscript(healthy)
	cfg.Sources.AntigravityCLI = manualRoots(emptyRoot, agRoot, healthy)
	mixed := report()
	verify(statusFind(t, mixed, model.AntigravityCLI), "ready", healthy, 1, agFault)
	verify(statusFind(t, mixed, model.ClaudeCode), "conflict", claudeRoot, 0, clFault)
}
