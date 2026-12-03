package logging_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/logging"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestLoggingFallsBackToStderrWithActionableStatus(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	blocker := filepath.Join(root, "logs")
	if err := os.WriteFile(blocker, []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	log := new(logging.Initializer).InitIn("test", root, logging.Options{Stderr: &stderr, LookupEnv: ignoreEnv})
	if log.Status.State != "stderr" || log.Status.Dir != nil || log.Status.Message == nil {
		t.Fatalf("unwritable log location did not report stderr fallback: %+v", log.Status)
	}
	log.Logger.Info("STARTUP-CONTINUED")
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	if body := stderr.String(); !strings.Contains(body, "STARTUP-CONTINUED") || !strings.Contains(body, *log.Status.Message) {
		t.Fatalf("stderr missing startup marker or diagnostic: %q", body)
	}
	if body, err := os.ReadFile(blocker); err != nil || string(body) != "not a directory" {
		t.Fatalf("fallback modified original blocking file: %q, %v", body, err)
	}
}

func TestLoggingUTCDailyRotationKeepsExistingLogs(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	dir := filepath.Join(root, "logs")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(dir, "tokenscope.log.2000-01-01")
	if err := os.WriteFile(old, []byte("prior log\n"), 0600); err != nil {
		t.Fatal(err)
	}
	first := filepath.Join(dir, "tokenscope.log.2026-08-10")
	next := filepath.Join(dir, "tokenscope.log.2026-08-11")
	if err := os.WriteFile(first, []byte("preexisting\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var now atomic.Int64
	day1 := time.Date(2026, 8, 10, 23, 59, 59, 0, time.UTC)
	now.Store(day1.Unix())
	log := new(logging.Initializer).InitIn("test", root, logging.Options{
		LookupEnv: ignoreEnv,
		Now: func() time.Time {
			return time.Unix(now.Load(), 0).In(time.FixedZone("fixture UTC+8", 8*60*60))
		},
	})
	defer log.Close()
	if log.Status.State != "ok" || log.Status.Dir == nil || *log.Status.Dir != dir || log.Status.Message != nil {
		t.Fatalf("writable log location did not start: %+v", log.Status)
	}
	log.Logger.Debug("UNEXPECTED-DEBUG")
	log.Logger.Info("BEFORE-UTC-MIDNIGHT")
	waitForRecord(t, first, "BEFORE-UTC-MIDNIGHT")
	now.Store(day1.Add(time.Second).Unix())
	log.Logger.Info("AFTER-UTC-MIDNIGHT")
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	checks := map[string][]string{
		old:   {"prior log"},
		first: {"preexisting", "BEFORE-UTC-MIDNIGHT", "Z", "INFO", "logging_test"},
		next:  {"AFTER-UTC-MIDNIGHT"},
	}
	for path, markers := range checks {
		output, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, marker := range markers {
			if !strings.Contains(string(output), marker) {
				t.Errorf("%s lacks %q: %s", path, marker, output)
			}
		}
		if strings.Contains(string(output), "UNEXPECTED-DEBUG") {
			t.Errorf("default log level must suppress debug: %s", output)
		}
	}
}

func TestLoggingRUSTLOGAndRepeatedInit(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	var stderr bytes.Buffer
	init := new(logging.Initializer)
	log := init.InitIn("first", root, logging.Options{
		Stderr: &stderr,
		LookupEnv: func(key string) string {
			if key == "RUST_LOG" {
				return "debug"
			}
			return ""
		},
	})
	defer log.Close()
	duplicate := init.InitIn("second", root, logging.Options{Stderr: &stderr, LookupEnv: ignoreEnv})
	if duplicate.Status.State != "off" || duplicate.Status.Dir != nil || duplicate.Status.Message == nil {
		t.Fatalf("duplicate initialization did not preserve the first writer: %+v", duplicate.Status)
	}
	duplicate.Logger.Info("SHOULD-NOT-BE-LOGGED")
	if err := duplicate.Close(); err != nil {
		t.Fatal(err)
	}
	log.Logger.Debug("VISIBLE-DEBUG")
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	names, err := filepath.Glob(filepath.Join(root, "logs", "tokenscope.log.*"))
	if err != nil || len(names) != 1 {
		t.Fatalf("logging generated unexpected files: %v, %v", names, err)
	}
	body, err := os.ReadFile(names[0])
	if err != nil || !strings.Contains(string(body), "VISIBLE-DEBUG") || strings.Contains(string(body), "SHOULD-NOT-BE-LOGGED") {
		t.Fatalf("unexpected writer/level after duplicate: %s, %v", body, err)
	}
}

func TestLoggingRUSTLOGModuleDirectivePreservesBroaderDefault(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	log := new(logging.Initializer).InitIn("scoped", root, logging.Options{
		LookupEnv: func(string) string { return "warn,tokenscope::logging=info,tokenscope::logging_test=debug" },
	})
	defer log.Close()
	if log.Status.State != "ok" {
		t.Fatalf("logger not initialized: %+v", log.Status)
	}
	log.Logger.Debug("MODULE-DEBUG")
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	names, err := filepath.Glob(filepath.Join(root, "logs", "tokenscope.log.*"))
	if err != nil || len(names) != 1 {
		t.Fatalf("logging generated unexpected files: %v, %v", names, err)
	}
	body, err := os.ReadFile(names[0])
	if err != nil || !strings.Contains(string(body), "MODULE-DEBUG") ||
		!strings.Contains(string(body), "日志系统初始化完成") {
		t.Fatalf("module directives did not override the general threshold: %s, %v", body, err)
	}
}

func ignoreEnv(string) string { return "" }

func waitForRecord(t *testing.T, path, marker string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if body, err := os.ReadFile(path); err == nil && strings.Contains(string(body), marker) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("record %q never reached %s", marker, path)
}
