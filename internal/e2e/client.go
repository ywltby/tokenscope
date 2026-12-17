// Package e2e drives the upstream native MyGo automation socket.
package e2e

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"sync/atomic"
	"time"
)

const maxResponseBytes = 64 << 20

type Client struct {
	endpoint string
	timeout  time.Duration
	next     atomic.Uint64
}

func NewClient(endpoint string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	return &Client{endpoint: endpoint, timeout: timeout}
}

type ProtocolError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *ProtocolError) Error() string { return e.Code + ": " + e.Message }

type Rect struct {
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
}

func (r Rect) Center() (float64, float64) { return r.X + r.Width/2, r.Y + r.Height/2 }

type Window struct {
	ID            int    `json:"id"`
	Title         string `json:"title"`
	Kind          string `json:"kind"`
	Bounds        Rect   `json:"bounds"`
	ContentBounds Rect   `json:"contentBounds"`
	Visible       bool   `json:"visible"`
	Focused       bool   `json:"focused"`
}
type Node struct {
	ID          string          `json:"id"`
	Parent      string          `json:"parent"`
	Role        string          `json:"role"`
	Label       string          `json:"label"`
	Value       string          `json:"value"`
	Description string          `json:"description"`
	Placeholder string          `json:"placeholder"`
	Bounds      Rect            `json:"bounds"`
	States      []string        `json:"states"`
	Actions     []string        `json:"actions"`
	Key         json.RawMessage `json:"key"`
	DescribedBy []string        `json:"describedBy"`
	WebView     bool            `json:"webView"`
	Now         *float64        `json:"now"`
	Min         *float64        `json:"min"`
	Max         *float64        `json:"max"`
	Step        *float64        `json:"step"`
}

func (n Node) Supports(action string) bool { return slices.Contains(n.Actions, action) }

type Tree struct {
	Window        int      `json:"window"`
	Focus         string   `json:"focus"`
	Nodes         []Node   `json:"nodes"`
	Announcements []string `json:"announcements"`
}

type InputEvent struct {
	Type       string   `json:"type"`
	X          float64  `json:"x,omitempty"`
	Y          float64  `json:"y,omitempty"`
	DX         float64  `json:"dx,omitempty"`
	DY         float64  `json:"dy,omitempty"`
	Precise    bool     `json:"precise,omitempty"`
	ClickCount int      `json:"clicks,omitempty"`
	Key        string   `json:"key,omitempty"`
	Text       string   `json:"text,omitempty"`
	Mods       []string `json:"mods,omitempty"`
}

type Capture struct {
	PNG    []byte `json:"png"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

func (c *Client) request(ctx context.Context, method string, params any, dst any) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	d := net.Dialer{}
	conn, err := d.DialContext(ctx, "unix", c.endpoint)
	if err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	if err = conn.SetDeadline(deadline); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()
	ioErr := func(err error) error {
		if cause := ctx.Err(); cause != nil {
			err = cause
		} else if errors.Is(err, os.ErrDeadlineExceeded) {
			err = context.DeadlineExceeded
		}
		return fmt.Errorf("%s: %w", method, err)
	}
	id := c.next.Add(1)
	req := struct {
		ID     uint64 `json:"id"`
		Method string `json:"method"`
		Params any    `json:"params,omitempty"`
	}{id, method, params}
	if err = json.NewEncoder(conn).Encode(req); err != nil {
		return ioErr(err)
	}
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 4096), maxResponseBytes)
	if !sc.Scan() {
		if err = sc.Err(); err != nil {
			return ioErr(err)
		}
		return fmt.Errorf("%s: upstream closed before response", method)
	}
	var env struct {
		ID     uint64          `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  *ProtocolError  `json:"error"`
	}
	if err = json.Unmarshal(sc.Bytes(), &env); err != nil {
		return fmt.Errorf("%s: invalid response: %w", method, err)
	}
	if env.ID != id {
		return fmt.Errorf("%s: unexpected response id %d (want %d)", method, env.ID, id)
	}
	if env.Error != nil {
		return fmt.Errorf("%s: %w", method, env.Error)
	}
	if len(env.Result) == 0 {
		return fmt.Errorf("%s: response has no result", method)
	}
	if dst == nil {
		return nil
	}
	if err = json.Unmarshal(env.Result, dst); err != nil {
		return fmt.Errorf("%s: invalid result: %w", method, err)
	}
	return nil
}
func (c *Client) Windows(ctx context.Context) ([]Window, error) {
	var out struct {
		Windows []Window `json:"windows"`
	}
	err := c.request(ctx, "windows", nil, &out)
	return out.Windows, err
}
func (c *Client) Tree(ctx context.Context, w int) (Tree, error) {
	var out Tree
	err := c.request(ctx, "tree", map[string]int{"window": w}, &out)
	return out, err
}
func (c *Client) Act(ctx context.Context, w int, id, action string, value any) error {
	p := map[string]any{"window": w, "id": id, "action": action}
	switch v := value.(type) {
	case nil:
	case string:
		p["text"] = v
	case [2]int:
		p["from"], p["to"] = v[0], v[1]
	default:
		return fmt.Errorf("unsupported value for %s", action)
	}
	return c.request(ctx, "act", p, nil)
}
func (c *Client) Input(ctx context.Context, w int, events ...InputEvent) error {
	return c.request(ctx, "input", map[string]any{"window": w, "events": events}, nil)
}
func (c *Client) Capture(ctx context.Context, w int) (Capture, error) {
	var out Capture
	err := c.request(ctx, "capture", map[string]int{"window": w}, &out)
	return out, err
}
func (c *Client) Idle(ctx context.Context, w int, wait time.Duration) error {
	return c.request(ctx, "idle", map[string]int{"window": w, "timeout": int(wait.Milliseconds())}, nil)
}
