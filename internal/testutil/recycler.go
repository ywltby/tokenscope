package testutil

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

// One private pipe per Go test binary. The worker exits on stdin EOF when
// the binary exits. Outstanding fixtures are never recycled on disconnect.
var worker fixtureRecycler

type fixtureRecycler struct {
	mu      sync.Mutex
	cmd     *exec.Cmd
	input   io.WriteCloser
	replies *json.Decoder
}

func (r *fixtureRecycler) request(repo, action, root string) (int, error) {
	// A request and its receipt must stay together even under t.Parallel.
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cmd == nil {
		script := filepath.Join(repo, "scripts", "go_fixture_recycler.py")
		info, err := os.Lstat(script)
		if err != nil || !info.Mode().IsRegular() {
			return 0, fmt.Errorf("missing fixture worker at %q: %v", script, err)
		}
		cmd := exec.Command("python", "-B", "-E", "-s", "-X", "utf8", script)
		cmd.Dir = repo
		cmd.Stderr = os.Stderr
		if err := r.start(cmd); err != nil {
			return 0, err
		}
	}
	if r.cmd.Dir != repo || filepath.Dir(root) != GoFixtureParent(repo) {
		return 0, fmt.Errorf("wrong fixture checkout for %q", root)
	}
	pid := r.cmd.Process.Pid
	return pid, r.exchange(action+" "+filepath.Base(root), 45*time.Second)
}

func (r *fixtureRecycler) start(cmd *exec.Cmd) error {
	input, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		input.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	r.cmd, r.input, r.replies = cmd, input, json.NewDecoder(output)
	return nil
}

func (r *fixtureRecycler) exchange(request string, timeout time.Duration) error {
	var reply struct {
		Request string
		OK      bool
		Error   string
	}
	// Bound both the write and the read. A lost reply may follow a successful
	// Shell operation, so never resend a request after a protocol failure.
	process := r.cmd.Process
	timer := time.AfterFunc(timeout, func() { _ = process.Kill() })
	_, err := fmt.Fprintln(r.input, request)
	if err == nil {
		err = r.replies.Decode(&reply)
	}
	if !timer.Stop() {
		err = fmt.Errorf("fixture worker timeout after %s", timeout)
	}
	if err == nil && reply.Request != request {
		err = fmt.Errorf("fixture reply mismatch: %q for %q", reply.Request, request)
	}
	if err != nil {
		r.input.Close()
		_ = process.Kill()
		_ = r.cmd.Wait()
		r.cmd, r.input, r.replies = nil, nil, nil
		return err
	}
	if !reply.OK {
		return errors.New("fixture worker rejected request: " + reply.Error)
	}
	return nil
}
