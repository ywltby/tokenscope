package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestNativeProtocolTimeoutErrorsAndRequestIdentity(t *testing.T) {
	for _, tc := range []struct {
		name  string
		wait  bool
		code  string
		badID bool
	}{
		{name: "response"},
		{name: "remote-error", code: "no_element"},
		{name: "wrong-response-id", badID: true},
		{name: "bounded-wait", wait: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(testutil.RecycledTempDir(t), "a.sock")
			l, err := net.Listen("unix", path)
			if err != nil {
				t.Fatal(err)
			}
			stop := make(chan struct{})
			done := make(chan error, 1)
			defer func() {
				close(stop)
				_ = l.Close()
				if err := <-done; err != nil {
					t.Error(err)
				}
			}()
			go func() {
				c, err := l.Accept()
				if err != nil {
					done <- err
					return
				}
				defer c.Close()
				var m struct {
					ID     uint64
					Method string
				}
				if err := json.NewDecoder(c).Decode(&m); err != nil {
					done <- err
					return
				}
				if m.Method != "windows" || m.ID == 0 {
					done <- errors.New("malformed request")
					return
				}
				if tc.wait {
					<-stop
					done <- nil
					return
				}
				if tc.badID {
					m.ID++
				}
				reply := map[string]any{"id": m.ID}
				if tc.code != "" {
					reply["error"] = map[string]string{"code": tc.code, "message": "synthetic rejection"}
				} else {
					reply["result"] = map[string]any{"windows": []map[string]any{{"id": 1, "kind": "content", "title": "TokenScope"}}}
				}
				done <- json.NewEncoder(c).Encode(reply)
			}()
			ctx := t.Context()
			client := NewClient(path, time.Second)
			if tc.wait {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 200*time.Millisecond)
				defer cancel()
			}
			win, err := client.Windows(ctx)
			switch {
			case tc.wait:
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("deadline not propagated: %v", err)
				}
			case tc.code != "":
				var remote *ProtocolError
				if !errors.As(err, &remote) || remote.Code != tc.code {
					t.Fatalf("remote error lost: %v", err)
				}
			case tc.badID:
				if err == nil {
					t.Fatal("accepted response for a different request")
				}
			default:
				if err != nil || len(win) != 1 || win[0].Title != "TokenScope" {
					t.Fatalf("windows=%v err=%v", win, err)
				}
			}
		})
	}
}

func TestNativeEvidencePersistsUTF8AndFailureStatus(t *testing.T) {
	dir := testutil.RecycledTempDir(t)
	data := map[string]any{"status": "failed", "error": "场景错误"}
	if err := writeEvidence(dir, data); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "evidence.json"))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]string
	if err := json.Unmarshal(raw, &got); err != nil || got["error"] != "场景错误" || got["status"] != "failed" {
		t.Fatalf("evidence=%q err=%v", raw, err)
	}
}

func TestNativeEvidenceNeverOverwritesAHardlinkedWitness(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	out := filepath.Join(root, "out")
	if err := os.Mkdir(out, 0700); err != nil {
		t.Fatal(err)
	}
	witness := filepath.Join(root, "witness")
	if err := os.WriteFile(witness, []byte("unchanged"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(witness, filepath.Join(out, "evidence.json")); err != nil {
		t.Fatal(err)
	}
	_ = writeEvidence(out, map[string]bool{"ok": true})
	raw, err := os.ReadFile(witness)
	if err != nil || string(raw) != "unchanged" {
		t.Fatalf("reused evidence path wrote its alias: %q %v", raw, err)
	}
}
