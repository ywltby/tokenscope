package integration_test

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

// Exercise the reader, the persisted value, and the real manifest CLI together.
// In particular, the historian stores the unspecified session as SQL NULL.
func TestZCodeNullableSessionManifestAfterCollection(t *testing.T) {
	for _, tc := range []struct{ name, recordID string }{
		{"ordinary ID", "r-null"}, {"information separator ID", "\x1c"},
	} {
		t.Run(tc.name, func(t *testing.T) { testZCodeManifestAfterCollection(t, tc.recordID) })
	}
}

func testZCodeManifestAfterCollection(t *testing.T, recordID string) {
	t.Helper()
	ctx := t.Context()
	root := testutil.RecycledTempDir(t)
	source := filepath.Join(root, "ledger.sqlite")
	writer, err := sqliteengine.OpenReadWrite(source, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, seedErr := writer.ExecContext(ctx, `CREATE TABLE model_usage (
		id TEXT PRIMARY KEY, session_id TEXT, model_id TEXT, started_at INTEGER, status TEXT,
		input_tokens INTEGER, output_tokens INTEGER, cache_read_input_tokens INTEGER, cache_creation_input_tokens INTEGER)`)
	if seedErr == nil {
		_, seedErr = writer.ExecContext(ctx, `INSERT INTO model_usage
			VALUES (?,NULL,'sample-model',1700000000123,'completed',12,3,0,0)`, recordID)
	}
	if closeErr := writer.Close(); seedErr != nil || closeErr != nil {
		t.Fatalf("seed synthetic ZCode ledger: %v / %v", seedErr, closeErr)
	}
	data := filepath.Join(root, "owned")
	if err := os.Mkdir(data, 0700); err != nil {
		t.Fatal(err)
	}
	app := model.ZCode
	historyPath := filepath.Join(data, "history.db")
	opts := portReportOptions(data, []report.SourcePlan{{Agent: app, Root: source}})
	opts.Agent, opts.HistoryPath, opts.AcceptanceRoot = &app, historyPath, root
	svc := report.NewService(report.ServiceConfig{})
	t.Cleanup(func() { _ = svc.Close() })
	handle, err := svc.QueryBegin(ctx, opts, false)
	if err != nil {
		t.Fatal(err)
	}
	summary, err := svc.QuerySummary(ctx, handle.QueryID)
	svc.Release(handle.QueryID)
	if err != nil || summary.Totals.Requests != 1 || summary.Totals.Tokens.Total().String() != "15" {
		t.Fatalf("native collection must yield one request and 15 tokens, got %+v: %v", summary.Totals, err)
	}
	if err := svc.Close(); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(testutil.CheckoutRoot(t), "scripts", "inspect_history.py")
	for _, test := range []struct {
		name        string
		session     any
		input       int
		field       string
		want, saved string
	}{
		{name: "null session matches", input: 12},
		{name: "empty session differs", session: "", input: 12, field: "session_id", want: `""`, saved: "null"},
		{name: "one bucket differs", input: 13, field: "input_tokens", want: "13", saved: "12"},
	} {
		t.Run(test.name, func(t *testing.T) {
			event := map[string]any{
				"app": "zcode", "record_id": recordID, "session_id": test.session, "model_raw": "sample-model",
				"project_key": nil, "session_initial_cwd": nil, "event_cwd": nil,
				"input_tokens": test.input, "output_tokens": 3, "cache_write_tokens": 0, "cache_read_tokens": 0,
			}
			contents, err := json.Marshal(map[string]any{"schema_version": 1, "events": []any{event}})
			if err != nil {
				t.Fatal(err)
			}
			manifest := filepath.Join(root, "预期.json")
			if err := os.WriteFile(manifest, contents, 0600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), "python", "-B", "-X", "utf8", script, historyPath, "--verify-manifest", manifest)
			raw, err := cmd.Output()
			code := 0
			if err != nil {
				var exited *exec.ExitError
				if !errors.As(err, &exited) {
					t.Fatal(err)
				}
				code = exited.ExitCode()
				if code != 1 {
					t.Fatalf("unexpected CLI exit %d: %s\n%s", code, raw, exited.Stderr)
				}
			}
			var result struct {
				Version  int            `json:"schema_version"`
				OK       bool           `json:"ok"`
				Summary  map[string]int `json:"summary"`
				Problems []struct {
					Kind     string          `json:"kind"`
					Identity []string        `json:"identity"`
					Field    string          `json:"field"`
					Expected json.RawMessage `json:"expected"`
					Actual   json.RawMessage `json:"actual"`
				} `json:"problems"`
			}
			if err := json.Unmarshal(raw, &result); err != nil || result.Version != 1 {
				t.Fatalf("invalid manifest result: %s (%v)", raw, err)
			}
			if test.field == "" {
				if code != 0 || !result.OK || len(result.Problems) != 0 ||
					result.Summary["requests"] != 1 || result.Summary["input"] != 12 || result.Summary["output"] != 3 {
					t.Fatalf("unexpected successful-verify result [%d] %s", code, raw)
				}
				return
			}
			if code != 1 || result.OK || result.Summary != nil || len(result.Problems) != 1 {
				t.Fatalf("expected one difference [%d] %s", code, raw)
			}
			p := result.Problems[0]
			if p.Kind != "field" || !slices.Equal(p.Identity, []string{"zcode", recordID}) || p.Field != test.field ||
				string(p.Expected) != test.want || string(p.Actual) != test.saved {
				t.Fatalf("unexpected field difference: %s", raw)
			}
		})
	}
}
