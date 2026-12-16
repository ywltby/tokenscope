//go:build windows

package report

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestZCodeWALOnlyUpdatesBusyRecoveryAndDisabledRetention(t *testing.T) {
	ctx := t.Context()
	root := testutil.RecycledTempDir(t)
	home := filepath.Join(root, "home")
	config := discovery.ContextForHome(home, discovery.StartupEnv{})
	path := config.DefaultRoots[model.ZCode][0]
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	// Make committed WAL generations in a separate synthetic writer. Copy its
	// pages before closing it so the source snapshot has no writer or SHM.
	writerPath := filepath.Join(root, "writer.db")
	writer, err := sqliteengine.OpenReadWrite(writerPath, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	exec := func(query string) {
		t.Helper()
		if _, err := writer.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	exec("PRAGMA wal_autocheckpoint=0")
	exec(`CREATE TABLE model_usage (
		id TEXT PRIMARY KEY, session_id TEXT, model_id TEXT, started_at INTEGER, status TEXT,
		input_tokens INTEGER, output_tokens INTEGER, cache_read_input_tokens INTEGER, cache_creation_input_tokens INTEGER
	)`)
	exec("INSERT INTO model_usage VALUES ('r','s','synthetic',1700000000123,'completed',100,10,30,20)")
	exec("PRAGMA wal_checkpoint(TRUNCATE)")
	read := func(file string) []byte {
		t.Helper()
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	publish := func(file string, data []byte) {
		t.Helper()
		if err := os.WriteFile(file, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	base := read(writerPath)
	publish(path, base)
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	var wal []byte
	change := func(sql string) {
		t.Helper()
		exec(sql)
		wal = read(writerPath + "-wal")
		if !bytes.Equal(read(writerPath), base) || len(wal) <= 32 {
			t.Fatal("writer checkpointed the WAL-only test data")
		}
		publish(path+"-wal", wal)
	}
	svc := NewService(ServiceConfig{})
	defer svc.Close()
	app := model.ZCode
	opts := SummaryOptions{DataDir: filepath.Join(root, "data"), Discovery: &config, Agent: &app}
	summary := func(want string, busy bool) uint64 {
		t.Helper()
		h, err := svc.QueryBegin(ctx, opts, false)
		if err != nil {
			t.Fatal(err)
		}
		defer svc.Release(h.QueryID)
		s, err := svc.QuerySummary(ctx, h.QueryID)
		if err != nil || s.Totals.Requests != 1 || s.Totals.Tokens.Total().String() != want {
			t.Fatalf("want %s; got %+v; warnings=%v err=%v", want, s.Totals, s.Warnings, err)
		}
		statuses, err := svc.SourceStatuses(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(statuses, func(status SourceStatus) bool { return status.Agent == app })
		if i < 0 {
			t.Fatal("missing ZCode source status")
		}
		foundBusy := slices.ContainsFunc(statuses[i].Diagnostics, func(fault SourceFault) bool { return fault.Kind == FaultZCodeBusy })
		if foundBusy != busy {
			t.Fatalf("busy = %t, want %t; status=%+v", foundBusy, busy, statuses[i])
		}
		if s.ZCodeRuntimeRevision == 0 || statuses[i].ZCodeRuntimeRevision != s.ZCodeRuntimeRevision {
			t.Fatalf("inconsistent collection revisions: status %d, summary %d", statuses[i].ZCodeRuntimeRevision, s.ZCodeRuntimeRevision)
		}
		return s.ZCodeRuntimeRevision
	}
	healthyRevision := summary("110", false)
	change("UPDATE model_usage SET input_tokens=120 WHERE id='r'")
	if updated := summary("130", false); updated != healthyRevision {
		t.Fatalf("usage-only update changed the diagnostics revision from %d to %d", healthyRevision, updated)
	}
	change("UPDATE model_usage SET input_tokens=150 WHERE id='r'")
	handle, err := os.OpenFile(path+"-wal", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	busyRevision := func() uint64 {
		defer handle.Close()
		revision := summary("130", true)
		if revision <= healthyRevision {
			t.Fatalf("busy revision %d did not supersede healthy revision %d", revision, healthyRevision)
		}
		if refreshed := summary("130", true); refreshed != revision {
			t.Fatalf("unchanged busy diagnostics changed revision from %d to %d", revision, refreshed)
		}
		return revision
	}()
	if recovered := summary("160", false); recovered <= busyRevision {
		t.Fatalf("recovery revision %d did not supersede busy before reopening: %d", recovered, busyRevision)
	}
	source := settings.DefaultSourceConfig()
	source.Enabled = false
	opts.Settings.Sources.ZCode = &source
	change("UPDATE model_usage SET input_tokens=240 WHERE id='r'")
	summary("160", false)
	source.Enabled = true
	summary("250", false)
	after, err := os.Stat(path)
	if err != nil || !after.ModTime().Equal(before.ModTime()) || !bytes.Equal(base, read(path)) || !bytes.Equal(wal, read(path+"-wal")) {
		t.Fatalf("collector modified source files: %v", err)
	}
	if _, err := os.Lstat(path + "-shm"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected SHM at detached source: %v", err)
	}
}

func TestZCodeStatusPinsRuntimeRevisionBeforeDiscovery(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	svc := NewService(ServiceConfig{})
	defer svc.Close()
	config := discovery.ContextForHome(filepath.Join(root, "home"), discovery.StartupEnv{})
	opts := SummaryOptions{DataDir: filepath.Join(root, "state"), Discovery: &config}
	state := &sourceDiagnostics{zcodeRuntimeRevision: 1, noticeRevision: 1}
	svc.sourceStates[opts.DataDir] = state
	config.Probe = func(string) discovery.RootProbe {
		// A collection finishes while this independent status walk is using
		// its earlier filesystem observation. The old walk cannot publish N+1.
		svc.mu.Lock()
		state.zcodeRuntimeRevision = 2
		svc.mu.Unlock()
		return discovery.RootProbe{State: discovery.Missing}
	}
	rows, err := svc.SourceStatuses(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(rows, func(status SourceStatus) bool { return status.Agent == model.ZCode })
	if i < 0 || rows[i].ZCodeRuntimeRevision != 1 {
		t.Fatalf("status returned the revision of a collection that finished during discovery: %+v", rows)
	}
}
