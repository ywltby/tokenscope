package golden

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestGoldenWorkspaceAndScopedEphemeralNormalization(t *testing.T) {
	const rust = `{
		"queries":{"all":{
			"summary":{"query_id":"q-rust","generated_at":"r","by":"project",
				"pricing_revision":"rules:12|C:\\Fixture\\pricing.toml:sha:aa|C:\\Fixture\\data\\m.json:missing|-:none",
				"sources":[{"stats":{"duplicates_dropped":5,"parsed_events":7}}],
				"groups":[{"key":"C:\\Fixture\\Projects\\One"}]},
			"events":{"query_id":"q-rust","rows":[{"cursor":"rust","event_cwd":"C:\\Fixture\\Projects\\One\\lib","project":"C:/FIXTURE/Projects/One","model":"model"}]},
			"drills":{"m":{"pricing_revision":"rules:12|C:\\Fixture\\pricing.toml:sha:aa|C:\\Fixture\\data\\m.json:missing|-:none","rows":[{"cursor":"rust","session_initial_cwd":"C:\\Fixture\\Projects\\Two"}]}}
		}},
		"source_status":[{"dir":"\\\\?\\C:\\Fixture\\agents","diagnostics":[{"kind":"root_conflict","path":"C:\\Fixture\\agents\\a","peer":"C:\\Fixture\\agents\\b"}]}],
		"pricing":{"path":"C:\\Fixture\\pricing.toml","modelsdev_path":"C:/Other/m.json","entries":[{"model":"model"}]},
		"history":{"usage_events":[{"event_key":"native|app|<WORKSPACE_ROOT>/agents/a|0|abcdef","event_cwd":"C:/Fixture/Projects/One/lib"}],
			"source_files":[{"root":"C:/Fixture/agents","path":"C:\\Fixture\\agents\\a"}]}
	}`
	const goOutput = `{
		"history":{"source_files":[{"root":"D:/More/workspace/agents","path":"d:/MORE/workspace/agents/a"}],
			"usage_events":[{"event_cwd":"D:/More/workspace/Projects/One/lib","event_key":"native|app|<WORKSPACE_ROOT>/agents/a|0|abcdef"}]},
		"pricing":{"entries":[{"model":"model"}],"modelsdev_path":"C:/Other/m.json","path":"D:/More/workspace/pricing.toml"},
		"source_status":[{"dir":"D:/More/workspace/agents","diagnostics":[{"kind":"root_conflict","path":"D:/More/workspace/agents/a","peer":"D:/More/workspace/agents/b"}]}],
		"queries":{"all":{
			"summary":{"generated_at":"g","query_id":"q-go","by":"project",
				"pricing_revision":"rules:12|D:/More/workspace/pricing.toml:sha:aa|D:/More/workspace/data/m.json:missing|-:none",
				"sources":[{"stats":{"parsed_events":7}}],"groups":[{"key":"D:/More/workspace/Projects/One"}]},
			"events":{"rows":[{"cursor":"go","event_cwd":"D:/More/workspace/Projects/One/lib","project":"D:/More/workspace/Projects/One","model":"model"}]},
			"drills":{"m":{"pricing_revision":"rules:12|D:/More/workspace/pricing.toml:sha:aa|D:/More/workspace/data/m.json:missing|-:none","rows":[{"cursor":"go","session_initial_cwd":"D:/More/workspace/Projects/Two"}]}}
		}}
	}`
	opts := Options{Fixture: "public", RustRoot: `C:\Fixture\`, GoRoot: `d:\More\workspace`}
	if err := Compare([]byte(rust), []byte(goOutput), opts); err != nil {
		t.Fatal(err)
	}
	normalized, err := Normalize([]byte(goOutput), opts.GoRoot)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(normalized), `"path":"<WORKSPACE_ROOT>/pricing.toml"`) ||
		!strings.Contains(string(normalized), "rules:12|<WORKSPACE_ROOT>/pricing.toml:sha:aa|<WORKSPACE_ROOT>/data/m.json:missing|-:none") {
		t.Fatalf("expected visibly normalized structured workspace paths and exact price signature in %s", normalized)
	}
	if err = Compare(normalized, []byte(goOutput), Options{Fixture: opts.Fixture, GoRoot: opts.GoRoot}); err != nil {
		t.Fatalf("portable replay: %v", err)
	}
}

func TestGoldenCannotMaskNumbersOrderingPathsOrProvenance(t *testing.T) {
	rust := []byte(`{
		"history":{"aliases":[{"cursor":"business-r","query_id":"business-a"}],"event_origins":[{"origin_key":"native|claude-code|<WORKSPACE_ROOT>/agent/log|0|0123456789abcdef"}]},
		"queries":{"a/b~c":{"summary":{"by":"model","groups":[{"key":"C:/root/not-a-path-model"}],"warnings":["look at C:/root/unapproved-text"],"totals":{"usd":"0.1000000000000000001","tokens":9007199254740993}}}},
		"pricing":{"path":"C:/root-neighbor/prices","modelsdev_path":"C:/root/../outside","entries":["A","B"]}
	}`)
	actual := []byte(`{
		"history":{"aliases":[{"cursor":"business-g","query_id":"business-b"}],"event_origins":[{"origin_key":"native|claude-code|<WORKSPACE_ROOT>/agent/log|0|1123456789abcdef"}]},
		"queries":{"a/b~c":{"summary":{"by":"model","groups":[{"key":"D:/other/not-a-path-model"}],"warnings":["look at D:/other/unapproved-text"],"totals":{"usd":"0.1000000000000000000","tokens":9007199254740992}}}},
		"pricing":{"path":"D:/other-neighbor/prices","modelsdev_path":"D:/other/../outside","entries":["B","A"]}
	}`)
	err := Compare(rust, actual, Options{Fixture: "numbers", RustRoot: "C:/root", GoRoot: "D:/other"})
	var mismatch *Mismatch
	if !errors.As(err, &mismatch) {
		t.Fatalf("expected typed mismatch, got %v", err)
	}
	want := []string{
		"/history/aliases/0/cursor", "/history/aliases/0/query_id", "/history/event_origins/0/origin_key",
		"/pricing/entries/0", "/pricing/entries/1", "/pricing/modelsdev_path", "/pricing/path",
		"/queries/a~1b~0c/summary/groups/0/key", "/queries/a~1b~0c/summary/totals/tokens", "/queries/a~1b~0c/summary/totals/usd",
		"/queries/a~1b~0c/summary/warnings/0",
	}
	if len(mismatch.Differences) != len(want) {
		t.Fatalf("masked or extra differences: %v", mismatch)
	}
	for index, diff := range mismatch.Differences {
		if diff.Pointer != want[index] || !strings.Contains(mismatch.Error(), want[index]) {
			t.Fatalf("difference index %d: %+v, want %s", index, diff, want[index])
		}
	}
	if string(mismatch.Differences[8].Rust) != "9007199254740993" || string(mismatch.Differences[8].Go) != "9007199254740992" {
		t.Fatalf("numeric tokens lost precision: %+v", mismatch.Differences[8])
	}
}

func TestGoldenApprovalsRequireExactFixturePointerAndValues(t *testing.T) {
	rust := []byte(`{"queries":{"cut":{"events":{"rows":[{"count":1},{"cost":"1.000"}]}}}}`)
	actual := []byte(`{"queries":{"cut":{"events":{"rows":[{"count":2,"shown":null},{"cost":"1.0"}]}}}}`)
	const base = "/queries/cut/events/rows"
	approvals := []ApprovedDifference{
		{Fixture: "cut", Pointer: base + "/0/count", Rust: json.RawMessage("1"), Go: json.RawMessage("2")},
		{Fixture: "cut", Pointer: base + "/0/shown", Go: json.RawMessage("null")},
		{Fixture: "cut", Pointer: base + "/1/cost", Rust: json.RawMessage(`"1.000"`), Go: json.RawMessage(`"1.0"`)},
	}
	if err := Compare(rust, actual, Options{Fixture: "cut", Approved: approvals}); err != nil {
		t.Fatalf("approved exact values failed: %v", err)
	}
	for _, c := range []struct {
		label, fixture string
		mutate         func([]ApprovedDifference, []byte) []byte
	}{
		{"other fixture", "different", func(_ []ApprovedDifference, a []byte) []byte { return a }},
		{"wrong actual value", "cut", func(_ []ApprovedDifference, a []byte) []byte {
			return []byte(strings.Replace(string(a), `"count":2`, `"count":3`, 1))
		}},
		{"stale approval", "cut", func(_ []ApprovedDifference, a []byte) []byte {
			return []byte(strings.Replace(string(a), `"count":2`, `"count":1`, 1))
		}},
		{"wildcard pointer", "cut", func(a []ApprovedDifference, raw []byte) []byte { a[0].Pointer = base + "/*/count"; return raw }},
		{"different value type", "cut", func(_ []ApprovedDifference, a []byte) []byte {
			return []byte(strings.Replace(string(a), `"count":2`, `"count":"2"`, 1))
		}},
		{"same numeric value, new spelling", "cut", func(_ []ApprovedDifference, a []byte) []byte {
			return []byte(strings.Replace(string(a), `"count":2`, `"count":2.0`, 1))
		}},
		{"duplicate annotation", "cut", func(a []ApprovedDifference, raw []byte) []byte { a[1] = a[0]; return raw }},
	} {
		t.Run(c.label, func(t *testing.T) {
			pairs := append([]ApprovedDifference{}, approvals...)
			output := c.mutate(pairs, actual)
			if err := Compare(rust, output, Options{Fixture: c.fixture, Approved: pairs}); err == nil {
				t.Fatalf("failed closed check unexpectedly accepted %s", output)
			}
		})
	}
}

func TestGoldenStrictJSONAndPathBoundarySemantics(t *testing.T) {
	for _, bad := range []string{
		`{"same":0,"same":0}`, `{}{}`, `{"x":"\ud800"}`, `{"x":tru}`,
	} {
		if _, err := Normalize([]byte(bad), ""); err == nil {
			t.Fatalf("malformed JSON was accepted: %s", bad)
		}
	}
	uncRust := []byte(`{"pricing":{"path":"\\\\?\\UNC\\HOST\\Share\\Fixture\\Mixed\\prices"}}`)
	uncGo := []byte(`{"pricing":{"path":"//else/share/copied/Mixed/prices"}}`)
	if err := Compare(uncRust, uncGo, Options{RustRoot: `\\host\share\fixture`, GoRoot: "//else/share/copied"}); err != nil {
		t.Fatalf("UNC equivalence: %v", err)
	}
	posixRust := []byte(`{"pricing":{"path":"/src/fixture/One\\Two"}}`)
	posixGo := []byte(`{"pricing":{"path":"/src/copy/One/Two"}}`)
	if err := Compare(posixRust, posixGo, Options{RustRoot: "/src/fixture", GoRoot: "/src/copy"}); err == nil {
		t.Fatal("POSIX filename backslash was treated as a separator")
	}
}

func TestGoldenJunctionWarningMapsOnlyItsStructuredPathToken(t *testing.T) {
	const lead, ending = "文件归属冲突：", " 认领；本轮隔离该文件（其余来源照常读取）"
	warning := func(path, parties string) string { return lead + path + " 同时被 " + parties + ending }
	rustFormat := warning(`C:\alpha\agents\session 同时被 quoted\file.jsonl`, "antigravity-cli 与 claude-code")
	goFormat := warning(`D:\beta\agents\session 同时被 quoted\file.jsonl`, "antigravity-cli 与 claude-code")
	doc := func(formatted string, other ...string) []byte {
		t.Helper()
		fields := map[string]any{"warnings": append([]string{formatted}, other...)}
		out, err := json.Marshal(map[string]any{"queries": map[string]any{"junction": map[string]any{
			"summary": fields, "events": fields, "drills": map[string]any{"day": fields},
		}}})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	opts := Options{Fixture: "junction", RustRoot: `C:\alpha`, GoRoot: `D:\beta`}
	if err := Compare(doc(rustFormat), doc(goFormat), opts); err != nil {
		t.Fatal(err)
	}
	canonical, err := Normalize(doc(rustFormat), opts.RustRoot)
	if err != nil || !strings.Contains(string(canonical), warning("<WORKSPACE_ROOT>/agents/session 同时被 quoted/file.jsonl", "antigravity-cli 与 claude-code")) {
		t.Fatalf("structured path, wording or exact participant order lost: %s (%v)", canonical, err)
	}
	for name, a := range map[string][]byte{
		"party changed":         doc(strings.Replace(goFormat, "claude-code", "codex", 1)),
		"party order changed":   doc(strings.Replace(goFormat, "antigravity-cli 与 claude-code", "claude-code 与 antigravity-cli", 1)),
		"relative path changed": doc(strings.Replace(goFormat, "file.jsonl", "other.jsonl", 1)),
	} {
		t.Run(name, func(t *testing.T) {
			var m *Mismatch
			if err := Compare(doc(rustFormat), a, opts); !errors.As(err, &m) || len(m.Differences) != 3 {
				t.Fatalf("expected all summary/page/drill diagnostics to show the change: %v", err)
			}
		})
	}
	if err := Compare(doc(rustFormat, "UNHANDLED "+rustFormat), doc(goFormat, "UNHANDLED "+goFormat), opts); err == nil {
		t.Fatal("unrelated diagnostic text was normalized")
	}
	nearby1 := strings.Replace(rustFormat, `C:\alpha`, `C:\alpha-other`, 1)
	nearby2 := strings.Replace(goFormat, `D:\beta`, `D:\beta-other`, 1)
	if err := Compare(doc(rustFormat, nearby1), doc(goFormat, nearby2), opts); err == nil {
		t.Fatal("neighboring root with same lexical prefix was normalized")
	}
}
