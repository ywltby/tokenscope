package e2e

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

func privacyQoderStatePath(c *Case, dir string) string {
	return filepath.Join(c.Root, "sources", dir, "projects", "-acceptance-workspace-tokenscope", dir+"-sess-1", "state.json")
}

func privacyQoderRuntimePath(c *Case, installDir string) string {
	return filepath.Join(c.Root, "sources", installDir, ".qoder-versions", "0.6.8", "resources",
		"app.asar.unpacked", "node_modules", "@qoder-ai", "qoder-agent-sdk", "dist", "_worker", "qoder-worker-runtime.e2e.mjs")
}

func seedQoderApp(c *Case, dir, installDir string, key []byte, useTranscriptCWD bool, input, write, read, output uint64) error {
	runtimePath := privacyQoderRuntimePath(c, installDir)
	workerDir := filepath.Dir(runtimePath)
	if err := os.MkdirAll(workerDir, 0o700); err != nil {
		return err
	}
	if err := privacyWrite(filepath.Join(workerDir, "runtime-info.json"), []byte(`{"entrypoint":"qoder-worker-runtime.e2e.mjs"}`)); err != nil {
		return err
	}
	parts := make([]string, len(key))
	for i, b := range key {
		parts[i] = fmt.Sprintf("%d", b)
	}
	mjs := fmt.Sprintf("class SessionStateDecryptionError extends Error {}\nconst key = Uint8Array.from([%s]);\n", strings.Join(parts, ","))
	if err := privacyWrite(runtimePath, []byte(mjs)); err != nil {
		return err
	}

	statePath := privacyQoderStatePath(c, dir)
	sessionID := dir + "-sess-1"
	projectRoot := `C:\acceptance\workspace\tokenscope`
	workspaceDirs := []string{projectRoot}
	if useTranscriptCWD {
		workspaceDirs = []string{}
	}
	// Exercise both the directory fallback and a self-contained workspace.
	transcript := filepath.Join(filepath.Dir(filepath.Dir(statePath)), sessionID+".jsonl")
	selection := "auto"
	if dir == "qoder" {
		selection = "claude-sonnet-4-5"
	}
	var lines strings.Builder
	for _, id := range []string{"first", "first", "second"} {
		line, _ := json.Marshal(map[string]any{"cwd": projectRoot, "type": "assistant", "sessionId": sessionID,
			"message": map[string]any{"model": selection, "id": id}, "requestTokenAnchor": map[string]string{"requestId": id}})
		lines.Write(line)
		lines.WriteByte('\n')
	}
	if err := privacyWrite(transcript, []byte(lines.String())); err != nil {
		return err
	}
	norm := "c:/acceptance/workspace/tokenscope"
	sum := sha256.Sum256([]byte(norm))
	aad, _ := json.Marshal(struct {
		SessionID   string `json:"sessionId"`
		ProjectHash string `json:"projectHash"`
		SegmentKey  string `json:"segmentKey,omitempty"`
	}{sessionID, hex.EncodeToString(sum[:]), "s0"})
	updatedAt := time.Now().UTC().Add(-2 * time.Minute).Format(time.RFC3339)
	plain, _ := json.Marshal(map[string]any{
		"updatedAt":       updatedAt,
		"latestRequestId": "second",
		"latest": map[string]any{
			"input_tokens": 40, "cache_creation_input_tokens": 2,
			"cache_read_input_tokens": 10, "output_tokens": 6,
		},
		"total": map[string]any{
			"input_tokens": input, "cache_creation_input_tokens": write,
			"cache_read_input_tokens": read, "output_tokens": output,
		},
		"credits": map[string]any{"byModel": map[string]any{"qfmodel": map[string]any{"count": 1}}},
	})
	block, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return err
	}
	nonce := make([]byte, 12)
	for i := range nonce {
		nonce[i] = byte(i + 7)
	}
	sealed := aead.Seal(nil, nonce, plain, aad)
	item := map[string]string{
		"c": "v1",
		"u": "",
		"n": base64.StdEncoding.EncodeToString(nonce),
		"p": base64.StdEncoding.EncodeToString(sealed[:len(sealed)-16]),
		"t": base64.StdEncoding.EncodeToString(sealed[len(sealed)-16:]),
	}
	doc, _ := json.Marshal(map[string]any{
		"sessionId":            sessionID,
		"revision":             int64(1),
		"createdAt":            updatedAt,
		"updatedAt":            updatedAt,
		"workspaceDirectories": workspaceDirs,
		"items":                map[string]any{"s0": item},
	})
	return privacyWrite(statePath, doc)
}

func seedPrivacyQoder(c *Case) error {
	keyQ := make([]byte, 32)
	keyCN := make([]byte, 32)
	for i := range 32 {
		keyQ[i] = byte(17 + i*3)
		keyCN[i] = byte(91 + i*5)
	}
	if err := seedQoderApp(c, "qoder", "qoder-install", keyQ, true, 150, 10, 50, 30); err != nil {
		return err
	}
	return seedQoderApp(c, "qoder-cn", "qoder-cn-install", keyCN, false, 80, 5, 20, 15)
}

func privacyCheckQoder(s *Session) error {
	for _, tc := range []struct {
		label, selection, project, totalIn, out, write, read string
	}{
		{"Qoder", "claude-sonnet-4-5", "C:/acceptance/workspace/tokenscope", "160", "30", "10", "50"},
		{"Qoder CN", "auto", "C:/acceptance/workspace/tokenscope", "85", "15", "5", "20"},
	} {
		if err := businessAppFilter(s, tc.label); err != nil {
			return err
		}
		if err := uiWaitRequests(s, 2, 12*time.Second); err != nil {
			return err
		}
		_, err := businessFindRow(s, "Request details", tc.label+" session row", func(r businessTableRow) bool {
			if !slices.Contains(r.Text, tc.project) || !slices.Contains(r.Text, tc.selection) || !strings.Contains(strings.Join(r.Text, " "), "Session total · 2 requests") {
				return false
			}
			for i := 0; i+4 <= len(r.Text); i++ {
				if slices.Equal(r.Text[i:i+4], []string{tc.totalIn, tc.out, tc.write, tc.read}) {
					return true
				}
			}
			return false
		})
		if err != nil {
			return fmt.Errorf("%s check: %w", tc.label, err)
		}
		shot := fmt.Sprintf("%s-session-%d.png", strings.ReplaceAll(strings.ToLower(tc.label), " ", "-"), len(s.Case.sessions))
		if err := s.Capture(shot); err != nil {
			return err
		}
		const title = "Usage by request"
		btn, err := uiWaitNode(s, tc.label+" request usage", func(n Node) bool {
			return strings.Contains(n.Label, "Session total · 2 requests") && n.Supports("press") && strings.Contains(n.Description, title)
		})
		if err != nil {
			return err
		}
		if err := s.Client.Act(s.Case.Ctx, s.Window, btn.ID, "press", nil); err != nil {
			return err
		}
		want := "1 · " + tc.selection + " · Usage unknown\n2 · " + tc.selection + " · Input 42 · Output 6 · Cache write 2 · Cache hit 10"
		if _, err := businessWaitPopover(s, title, []string{want}); err != nil {
			return err
		}
		if err := s.Capture("requests-" + shot); err != nil {
			return err
		}
		if err := s.Key("Escape"); err != nil {
			return err
		}
		if err := s.WaitGone(title); err != nil {
			return err
		}
	}
	return businessAppFilter(s, "All apps")
}

func privacyQoderFacts(c *Case) ([]privacyProjectionRow, error) {
	qRows, err := privacyReadProjection(c, "qoder")
	if err != nil {
		return nil, err
	}
	cnRows, err := privacyReadProjection(c, "qoder-cn")
	if err != nil {
		return nil, err
	}
	if len(qRows) != 1 || qRows[0].Input != "100" || qRows[0].Output != "30" || qRows[0].Write != "10" || qRows[0].Read != "50" || qRows[0].Model != "claude-sonnet-4-5" {
		return nil, fmt.Errorf("unexpected persisted Qoder facts: %+v", qRows)
	}
	if len(cnRows) != 1 || cnRows[0].Input != "60" || cnRows[0].Output != "15" || cnRows[0].Write != "5" || cnRows[0].Read != "20" || cnRows[0].Model != "auto" {
		return nil, fmt.Errorf("unexpected persisted Qoder CN facts: %+v", cnRows)
	}
	return append(qRows, cnRows...), nil
}

func verifyPrivacyQoderTrace(c *Case, rows []privacyTraceEntry) error {
	for _, want := range []struct {
		agent, state string
	}{
		{"qoder", privacyQoderStatePath(c, "qoder")},
		{"qoder-cn", privacyQoderStatePath(c, "qoder-cn")},
	} {
		if !slices.ContainsFunc(rows, func(e privacyTraceEntry) bool {
			return e.Event == "source_file_read" && e.Agent == want.agent && strings.EqualFold(e.Path, want.state)
		}) {
			return fmt.Errorf("missing isolated %s read after consent", want.agent)
		}
	}
	if !slices.ContainsFunc(rows, func(e privacyTraceEntry) bool { return e.Event == "qoder-scope" }) {
		return errors.New("missing qoder-scope acceptance trace record")
	}
	return nil
}
