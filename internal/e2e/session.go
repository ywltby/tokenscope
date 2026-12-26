package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
)

type Session struct {
	PID        int     `json:"pid"`
	Window     int     `json:"window"`
	Endpoint   string  `json:"endpoint"`
	DurationMS int64   `json:"duration_ms"`
	ExitCode   *int    `json:"exit_code,omitempty"`
	Client     *Client `json:"-"`
	Case       *Case   `json:"-"`
	cmd        *exec.Cmd
	done       chan struct{}
	err        error
}

func (c *Case) Start(overrides ...map[string]string) (*Session, error) {
	n := len(c.sessions) + 1
	path := filepath.Join(c.Root, fmt.Sprintf("a%d.sock", n))
	if n == 1 && c.endpoint != "" {
		path = c.endpoint
	}
	cfg, err := acceptance.ValidateAcceptanceEnv(c.Root, path, acceptance.BeforeSpawn)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrPreflight, err)
	}
	s, err := c.spawn(cfg.Root, cfg.Endpoint, overrides...)
	if err != nil {
		return nil, err
	}
	waitCtx, stop := context.WithTimeout(c.Ctx, 18*time.Second)
	defer stop()
	var observations []Window
	err = until(waitCtx, s.done, func() (bool, error) {
		observations, err = s.Client.Windows(waitCtx)
		if err != nil {
			return false, err
		}
		for _, w := range observations {
			if w.Kind == "page" {
				return false, errors.New("unexpected WebView automation window")
			}
			if w.Visible && w.Kind == "content" && w.Title == "TokenScope" {
				s.Window = w.ID
				return true, nil
			}
		}
		return false, fmt.Errorf("awaiting visible TokenScope content window (windows observed: %+v)", observations)
	})
	if err != nil {
		return nil, fmt.Errorf("startup PID %d: %w", s.PID, err)
	}
	return s, nil
}

func (c *Case) spawn(root, endpoint string, overrides ...map[string]string) (*Session, error) {
	env, err := c.childEnv(root, endpoint, overrides...)
	if err != nil {
		return nil, err
	}
	logPath := filepath.Join(c.Out, fmt.Sprintf("launch-%d.log", len(c.sessions)+1))
	log, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(c.Ctx, c.Exe)
	noLaunchConsole(cmd)
	cmd.Dir = c.Root
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = log, log
	started := time.Now()
	if err = cmd.Start(); err != nil {
		_ = log.Close()
		return nil, err
	}
	s := &Session{PID: cmd.Process.Pid, Endpoint: endpoint, Client: NewClient(endpoint, 5*time.Second), Case: c, cmd: cmd, done: make(chan struct{})}
	c.sessions = append(c.sessions, s)
	go func() {
		s.err = errors.Join(cmd.Wait(), log.Close())
		if cmd.ProcessState != nil {
			code := cmd.ProcessState.ExitCode()
			s.ExitCode = &code
		}
		s.DurationMS = time.Since(started).Milliseconds()
		close(s.done)
	}()
	return s, nil
}

func (c *Case) childEnv(root, endpoint string, overrides ...map[string]string) ([]string, error) {
	blocked := func(k string) bool {
		return strings.HasPrefix(k, "MYGO_") || strings.HasPrefix(k, "TOKENSCOPE_ACCEPTANCE_") ||
			slices.Contains([]string{"DSH_HOME", "MIMOCODE_HOME", "MIMOCODE_DB", "OPENCODE_DB", "XDG_DATA_HOME", "CODEX_HOME", "CLAUDE_CONFIG_DIR", "CODEBUDDY_CONFIG_DIR", "HOME", "USERPROFILE", "LOCALAPPDATA", "APPDATA", "TEMP", "TMP", "TMPDIR", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY"}, k)
	}
	values := map[string]string{}
	for _, in := range os.Environ() {
		k, v, ok := strings.Cut(in, "=")
		k = strings.ToUpper(k)
		if ok && k != "" && !blocked(k) {
			values[k] = v
		}
	}
	for k, v := range map[string]string{
		"USERPROFILE": c.Profile, "HOME": c.Profile, "LOCALAPPDATA": c.LocalAppData, "APPDATA": filepath.Join(c.Profile, "AppData", "Roaming"),
		"TMP": c.Root, "TEMP": c.Root, "TMPDIR": c.Root,
		"MYGO_LOCALE": "en", "TOKENSCOPE_ACCEPTANCE_ROOT": root, "MYGO_AUTOMATION": endpoint,
		"TOKENSCOPE_ACCEPTANCE_OPENER": "record", "TOKENSCOPE_ACCEPTANCE_PRICING_BASE": "http://127.0.0.1:1",
	} {
		values[k] = v
	}
	for _, o := range overrides {
		for k, v := range o {
			k = strings.ToUpper(k)
			switch k {
			case "MYGO_LOCALE", "TOKENSCOPE_ACCEPTANCE_ZOOM", "TOKENSCOPE_ACCEPTANCE_BOOT_STALL",
				"TOKENSCOPE_ACCEPTANCE_PRICING_BASE", "TOKENSCOPE_ACCEPTANCE_TEST_CASE",
				"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "RUST_LOG":
				values[k] = v
			default:
				return nil, fmt.Errorf("driver cannot override child environment %s", k)
			}
		}
	}
	out := make([]string, 0, len(values))
	for k, v := range values {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out, nil
}

// until uses observations of the real process, not fixed startup sleeps.
func until(ctx context.Context, done <-chan struct{}, f func() (bool, error)) error {
	ticker := time.NewTicker(110 * time.Millisecond)
	defer ticker.Stop()
	var last error
	for {
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), last)
		case <-done:
			return errors.Join(errors.New("application exited while waiting"), last)
		default:
		}
		ok, err := f()
		if ok {
			return nil
		}
		if err != nil {
			last = err
		}
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), last)
		case <-done:
			return errors.Join(errors.New("application exited while waiting"), last)
		case <-ticker.C:
		}
	}
}

func (s *Session) Tree() ([]Node, error) {
	t, err := s.Client.Tree(s.Case.Ctx, s.Window)
	if err != nil {
		return nil, err
	}
	for _, n := range t.Nodes {
		if n.WebView {
			return nil, errors.New("native tree contains a WebView")
		}
	}
	return t.Nodes, nil
}
func (s *Session) Wait(label string) (Node, error) { return s.waitNode(label, "") }
func (s *Session) waitNode(label, action string) (found Node, err error) {
	ctx, stop := context.WithTimeout(s.Case.Ctx, 10*time.Second)
	defer stop()
	err = until(ctx, s.done, func() (bool, error) {
		tr, e := s.Client.Tree(ctx, s.Window)
		if e != nil {
			return false, e
		}
		for _, n := range tr.Nodes {
			if n.Label == label && (action == "" || n.Supports(action)) {
				found = n
				return true, nil
			}
		}
		return false, fmt.Errorf("native tree lacks %q (action %q, %d nodes)", label, action, len(tr.Nodes))
	})
	return
}
func (s *Session) WaitGone(label string) error {
	ctx, stop := context.WithTimeout(s.Case.Ctx, 8*time.Second)
	defer stop()
	return until(ctx, s.done, func() (bool, error) {
		t, e := s.Client.Tree(ctx, s.Window)
		if e != nil {
			return false, e
		}
		for _, n := range t.Nodes {
			if n.Label == label {
				return false, fmt.Errorf("%q is still in the native tree", label)
			}
		}
		return true, nil
	})
}
func (s *Session) Has(label string) (bool, error) {
	tt, e := s.Tree()
	if e != nil {
		return false, e
	}
	for _, n := range tt {
		if n.Label == label {
			return true, nil
		}
	}
	return false, nil
}
func (s *Session) Action(label, action string, value any) error {
	n, err := s.waitNode(label, action)
	if err != nil {
		return err
	}
	return s.Client.Act(s.Case.Ctx, s.Window, n.ID, action, value)
}
func (s *Session) Press(label string) error { return s.Action(label, "press", nil) }
func (s *Session) Key(key string) error {
	return s.Client.Input(s.Case.Ctx, s.Window, InputEvent{Type: "key", Key: key})
}
func (s *Session) Click(x, y float64) error {
	return s.Client.Input(s.Case.Ctx, s.Window, InputEvent{Type: "click", X: x, Y: y})
}
func (s *Session) Move(x, y float64) error {
	return s.Client.Input(s.Case.Ctx, s.Window, InputEvent{Type: "pointerMove", X: x, Y: y})
}
func (s *Session) Scroll(x, y, dx, dy float64) error {
	return s.Client.Input(s.Case.Ctx, s.Window, InputEvent{Type: "wheel", X: x, Y: y, DX: dx, DY: dy})
}
func (s *Session) scrollPrecise(x, y, dx, dy float64) error {
	return s.Client.Input(s.Case.Ctx, s.Window, InputEvent{Type: "wheel", X: x, Y: y, DX: dx, DY: dy, Precise: true})
}

func (s *Session) Capture(name string) error {
	if filepath.Ext(name) == "" {
		name += ".png"
	}
	if name != filepath.Base(name) || filepath.Ext(name) != ".png" || !filepath.IsLocal(name) {
		return fmt.Errorf("invalid capture file name %q", name)
	}
	cap, err := s.Client.Capture(s.Case.Ctx, s.Window)
	if err != nil {
		return err
	}
	info, err := png.DecodeConfig(bytes.NewReader(cap.PNG))
	if err != nil {
		return fmt.Errorf("invalid native capture: %w", err)
	}
	if cap.Width != info.Width || cap.Height != info.Height || cap.Width < 1 || cap.Height < 1 {
		return errors.New("inconsistent native capture dimensions")
	}
	f, err := os.OpenFile(filepath.Join(s.Case.Out, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(cap.PNG)
	return errors.Join(err, f.Close())
}
func (s *Session) WindowAction(action string, args ...string) ([]byte, error) {
	select {
	case <-s.done:
		return nil, errors.New("managed window process has exited")
	default:
	}
	argv := []string{"-NoProfile", "-NonInteractive", "-File", filepath.Join(s.Case.Repo, "scripts", "native-window-action.ps1"), "-ProcessId", strconv.Itoa(s.PID), "-Action", action}
	argv = append(argv, args...)
	ctx, stop := context.WithTimeout(s.Case.Ctx, 12*time.Second)
	defer stop()
	p := exec.CommandContext(ctx, "pwsh", argv...)
	noLaunchConsole(p)
	b, err := p.CombinedOutput()
	if err != nil {
		return b, fmt.Errorf("window %s: %w (%s)", action, err, strings.TrimSpace(string(b)))
	}
	return b, nil
}
func (s *Session) Close() error {
	b, err := s.WindowAction("close")
	if err != nil {
		return err
	}
	if !strings.Contains(string(b), "CLOSED True") {
		return fmt.Errorf("WM_CLOSE was not posted: %s", b)
	}
	return nil
}
func (s *Session) Exit() error {
	ctx, stop := context.WithTimeout(s.Case.Ctx, 15*time.Second)
	defer stop()
	return s.waitExit(ctx)
}
func (s *Session) waitExit(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.done:
		return s.err
	}
}
func (s *Session) stop() error {
	select {
	case <-s.done:
		return nil
	default:
	}
	// A failed assertion is not permission to leave Explorer with an
	// orphaned notification icon. Give the managed app a native close first.
	if s.Window != 0 && s.Case.Ctx.Err() == nil && s.Close() == nil {
		ctx, cancel := context.WithTimeout(s.Case.Ctx, 3*time.Second)
		_ = until(ctx, s.done, func() (bool, error) {
			tree, err := s.Client.Tree(ctx, s.Window)
			if err != nil {
				return false, err
			}
			for _, n := range tree.Nodes {
				if (n.Label == "Exit" || n.Label == "退出") && n.Supports("press") {
					_ = s.Client.Act(ctx, s.Window, n.ID, "press", nil)
					break
				}
			}
			return false, nil
		})
		cancel()
		select {
		case <-s.done:
			return nil
		default:
		}
	}
	err := s.cmd.Process.Kill()
	if errors.Is(err, os.ErrProcessDone) {
		err = nil
	}
	ctx, stop := context.WithTimeout(context.Background(), 8*time.Second)
	defer stop()
	select {
	case <-s.done:
		return err
	case <-ctx.Done():
		return errors.Join(err, ctx.Err())
	}
}

// Only consult the waiter-owned fields after it has published process exit.
// Incomplete shutdown must still produce a durable failure record.
func (c *Case) launchEvidence() (launches []*Session) {
	for _, s := range c.sessions {
		select {
		case <-s.done:
			launches = append(launches, s)
		default:
			launches = append(launches, &Session{PID: s.PID, Window: s.Window, Endpoint: s.Endpoint})
		}
	}
	return launches
}

// limitJSON decodes a single bounded record written by the controlled builder.
func limitJSON(path string, v any) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	d := json.NewDecoder(io.LimitReader(f, 1<<20))
	if err = d.Decode(v); err != nil {
		return err
	}
	if err = d.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("trailing bytes in %s", filepath.Base(path))
	}
	return nil
}
