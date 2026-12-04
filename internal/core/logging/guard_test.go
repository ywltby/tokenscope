package logging_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/logging"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestLoggingChecksDailyLeafBeforeCreateAndRotate(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	var now atomic.Int64
	first := time.Date(2026, 12, 3, 22, 0, 0, 0, time.UTC)
	now.Store(first.Unix())
	next := filepath.Join(root, "logs", "tokenscope.log.2026-12-04")
	var stderr bytes.Buffer
	l := new(logging.Initializer).InitIn("test", root, logging.Options{
		Now:    func() time.Time { return time.Unix(now.Load(), 0) },
		Stderr: &stderr, LookupEnv: ignoreEnv,
		CheckFile: func(path string) error {
			if path == next {
				return errors.New("rotation target rejected")
			}
			return nil
		},
	})
	waitForRecord(t, filepath.Join(root, "logs", "tokenscope.log.2026-12-03"), "日志系统初始化完成")
	now.Store(first.Add(4 * time.Hour).Unix())
	l.Logger.Info("rotation attempted")
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(next); !os.IsNotExist(err) {
		t.Fatalf("rejected log was created: %v", err)
	}
	if !strings.Contains(stderr.String(), "rotation target rejected") {
		t.Fatalf("no rotation diagnostic: %s", stderr.String())
	}

	var blocked bytes.Buffer
	prohibited := filepath.Join(root, "blocked")
	log := new(logging.Initializer).InitIn("test", prohibited, logging.Options{
		Stderr: &blocked, LookupEnv: ignoreEnv, CheckFile: func(string) error { return errors.New("first open rejected") },
	})
	defer log.Close()
	if log.Status.State != "stderr" || !strings.Contains(blocked.String(), "first open rejected") {
		t.Fatalf("initial open did not fail closed: %+v %s", log.Status, blocked.String())
	}
	if _, err := os.Stat(prohibited); !os.IsNotExist(err) {
		t.Fatalf("guarded startup created parent: %v", err)
	}
}
