package golden

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestNativeWitnessChecksFullOriginalKeyBeforeMapping(t *testing.T) {
	base := testutil.RecycledTempDir(t)
	at := time.Date(2026, 5, 15, 0, 0, 0, 123, time.UTC)
	a := model.UsageEvent{Agent: model.ClaudeCode, SourcePath: filepath.Join(base, "agents", "example.jsonl"), TS: at, Line: 0, RecordID: "synthetic", Model: "mock", SessionID: "first", InputTokens: 1}
	copy := a
	copy.SessionID = "branch"
	copy.SourcePath = filepath.Join(base, "agents", "branch.jsonl")
	w := make(nativeWitnesses)
	for _, observed := range []model.UsageEvent{a, copy} {
		stable := observed
		stable.SourcePath = WorkspaceMarker + "/agents/" + filepath.Base(observed.SourcePath)
		if err := w.add(observed, stable); err != nil {
			t.Fatal(err)
		}
		got, err := w.attest(observed.Agent.String(), observed.NativeSourceKey())
		if err != nil || got != stable.NativeSourceKey() {
			t.Fatalf("attest=%q %v", got, err)
		}
		bad := observed.NativeSourceKey()
		if strings.HasSuffix(bad, "0") {
			bad = bad[:len(bad)-1] + "1"
		} else {
			bad = bad[:len(bad)-1] + "0"
		}
		if _, err := w.attest(observed.Agent.String(), bad); err == nil {
			t.Fatalf("accepted bad raw key %q", bad)
		}
		if _, err := w.attest(model.Codex.String(), observed.NativeSourceKey()); err == nil {
			t.Fatal("accepted native key for wrong application")
		}
	}
	if _, err := (nativeWitnesses{}).attest(a.Agent.String(), a.NativeSourceKey()); err == nil {
		t.Fatal("accepted missing witness")
	}
}

func TestGoldenNativeWitnessUsesParserToRecomputeOldMirror(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, "rollout-golden.jsonl")
	body := `{"timestamp":"2026-05-15T00:00:00Z","type":"session_meta","payload":{"id":"session"}}` + "\n" +
		`{"timestamp":"2026-05-15T00:00:01Z","type":"turn_context","payload":{"model":"synthetic-model"}}` + "\n" +
		`{"timestamp":"2026-05-15T00:00:02Z","type":"token_usage_record","payload":{"thread_id":"thread","response_id":"response","usage":{"input_tokens":7,"output_tokens":3,"cached_input_tokens":2,"cache_write_input_tokens":1,"reasoning_output_tokens":0,"total_tokens":10}}}` + "\n" +
		`{"timestamp":"2026-05-15T00:00:03Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":7,"output_tokens":3,"cached_input_tokens":2,"cache_write_input_tokens":1,"reasoning_output_tokens":0,"total_tokens":10}}}}` + "\n"
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	w := make(nativeWitnesses)
	if err := observeNativeFile(root, path, path, sourcePlan{Agent: model.Codex, Path: root}, nil, w); err != nil {
		t.Fatal(err)
	}
	old := model.UsageEvent{Agent: model.Codex, SourcePath: path, TS: time.Date(2026, 5, 15, 0, 0, 3, 0, time.UTC), Line: 3, Model: "synthetic-model", SessionID: "session", InputTokens: 4, OutputTokens: 3, CacheReadTokens: 2, CacheWriteTokens: 1}
	got, err := w.attest(model.Codex.String(), old.NativeSourceKey())
	old.SourcePath = WorkspaceMarker + "/rollout-golden.jsonl"
	if err != nil || got != old.NativeSourceKey() {
		t.Fatalf("mirror %q: %v, want %s", got, err, old.NativeSourceKey())
	}
}

func TestGoldenGoExportExercisesCursorAndFacts(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	at := time.Date(2026, 5, 15, 12, 0, 0, 0, time.UTC)
	for _, dir := range []string{"data", "agents/project"} {
		if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(dir)), 0700); err != nil {
			t.Fatal(err)
		}
	}
	spec := `{"sources":[{"agent":"claude-code","path":"agents"}],"queries":[{"name":"all","by":"day","drills":[{"name":"day","day":"2026-05-15"}]}]}`
	body := ""
	for i := 0; i < 7; i++ {
		body += fmt.Sprintf(`{"type":"assistant","timestamp":"2026-05-15T0%d:00:00Z","sessionId":"stub","message":{"id":"m%d","model":"synthetic-model","usage":{"input_tokens":%d,"output_tokens":2}}}`, i, i, i+3) + "\n"
	}
	for name, contents := range map[string]string{"oracle-input.json": spec, "agents/project/session.jsonl": body} {
		if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(name)), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	before := sha256.Sum256([]byte(body))
	data, err := ExportWorkspace(context.Background(), root, at, "UTC")
	if err != nil {
		t.Fatal(err)
	}
	frozen := at.Format(time.RFC3339Nano)
	for _, row := range data.History["history_meta"].([]map[string]any) {
		if row["key"] == "created_utc" && row["value"] != frozen {
			t.Errorf("history creation did not use frozen time: got %v want %s", row["value"], frozen)
		}
	}
	for _, row := range data.History["source_files"].([]map[string]any) {
		if row["last_seen_utc"] != frozen || row["last_success_utc"] != frozen {
			t.Errorf("history source stamp not frozen: last_seen=%v last_success=%v", row["last_seen_utc"], row["last_success_utc"])
		}
	}
	rows := data.Queries["all"].Events.Rows
	drill := data.Queries["all"].Drills["day"].Rows
	if len(rows) != 7 || len(drill) != 7 {
		t.Fatalf("page exhaustion: rows=%d drill=%d", len(rows), len(drill))
	}
	for i, r := range rows {
		if r.RecordID != fmt.Sprintf("m%d", 6-i) || r.RowID != drill[i].RowID {
			t.Fatalf("row order or drill mismatch at %d: %+v", i, r)
		}
	}
	if data.Queries["all"].Summary.Totals.Tokens.Input.String() != "42" {
		t.Fatal("wrong fixture total")
	}
	after, err := os.ReadFile(filepath.Join(root, "agents", "project", "session.jsonl"))
	if err != nil || sha256.Sum256(after) != before {
		t.Fatalf("source changed: %v", err)
	}
	raw, err := json.Marshal(data.History["usage_events"])
	if err != nil || strings.Count(string(raw), "native|claude-code|") != 7 || !strings.Contains(string(raw), "agents/project/session.jsonl") || strings.Contains(string(raw), "ts-go-") {
		t.Fatalf("history witness not re-rooted: %s %v", raw, err)
	}
}

func TestCodeBuddyGoldenExport(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	sourceFile := filepath.Join("projects", "demo", "s1.jsonl")
	if err := os.Mkdir(filepath.Join(root, "data"), 0700); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "fixtures", "codebuddy", sourceFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, filepath.Dir(sourceFile)), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, sourceFile), body, 0600); err != nil {
		t.Fatal(err)
	}
	spec := `{"sources":[{"agent":"codebuddy-cli","path":"projects"}],"queries":[{"name":"cli","agent":"codebuddy-cli","by":"model"}]}`
	if err := os.WriteFile(filepath.Join(root, "oracle-input.json"), []byte(spec), 0600); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
	data, err := ExportWorkspace(t.Context(), root, at, "UTC")
	if err != nil {
		t.Fatal(err)
	}
	q := data.Queries["cli"]
	counts := q.Summary.Totals.Tokens
	if q.Summary.Totals.Requests != 2 || counts.Input.String() != "300" || counts.Output.String() != "47" ||
		counts.CacheWrite.String() != "0" || counts.CacheRead.String() != "1400" {
		t.Fatalf("CodeBuddy totals %+v", q.Summary.Totals)
	}
	rows := q.Events.Rows
	if len(rows) != 2 || rows[0].RecordID != `["step","m1",2]` || rows[1].RecordID != `["step","m1",1]` ||
		rows[0].Model != "glm-5.3" || rows[1].Model != "hy4-preview" || rows[0].RowID == rows[1].RowID {
		t.Fatalf("CodeBuddy replay rows %+v", rows)
	}
	for _, row := range rows {
		if row.Agent != model.CodeBuddyCLI || row.SessionID != "s1" || row.Project != "C:/work/demo" {
			t.Errorf("CodeBuddy identity %+v", row)
		}
	}
	for _, s := range data.SourceStatus {
		if s.Agent == model.CodeBuddyCLI && s.Files == 1 && s.Enabled && s.Exists {
			return
		}
	}
	t.Fatalf("missing healthy CodeBuddy source: %+v", data.SourceStatus)
}

func TestDeepSeekGoldenExport(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	for _, d := range []string{"data", "sessions/p/s"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for path, contents := range map[string]string{
		"sessions/p/s/session.v4.jsonl": `{"type":"session","version":4,"isSeeded":false,"id":"s"}
{"type":"assistant/message","seq":0,"time":1000,"data":{"turn":1,"step":2,"usage":{"inputTokens":9,"outputTokens":2,"cacheReadTokens":8}}}
{"type":"compaction/summary","seq":1,"time":2000,"data":{"compactionId":"c","model":"example","usage":{"inputTokens":4,"outputTokens":1}}}
`,
		"oracle-input.json": `{"sources":[{"agent":"deepseek-harness","path":"sessions"}],"queries":[{"name":"dsh","agent":"deepseek-harness","by":"model"}]}`,
	} {
		if err := os.WriteFile(filepath.Join(root, path), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	data, err := ExportWorkspace(t.Context(), root, time.Unix(100, 0), "UTC")
	if err != nil {
		t.Fatal(err)
	}
	q := data.Queries["dsh"]
	if q.Summary.Totals.Requests != 2 || q.Summary.Totals.Tokens.Total().String() != "24" || len(q.Events.Rows) != 2 || q.Events.Rows[0].RecordID != `["compact","c"]` || q.Events.Rows[1].RecordID != `["slot",1,2,0]` {
		t.Fatalf("DeepSeek Harness export: %+v", q)
	}
}
