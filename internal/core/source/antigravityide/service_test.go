package antigravityide

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestServicePages(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(testutil.CheckoutRoot(t), "testdata/fixtures/antigravity-ide/service.json"))
	if err != nil {
		t.Fatal(err)
	}
	var compact bytes.Buffer
	if err = json.Compact(&compact, raw); err != nil {
		t.Fatal(err)
	}
	var f struct{ Head, Steps, Generators json.RawMessage }
	if err = json.Unmarshal(compact.Bytes(), &f); err != nil {
		t.Fatal(err)
	}
	headJSON, stepJSON, genJSON := string(f.Head), string(f.Steps), string(f.Generators)
	for _, tc := range []struct {
		name, steps, generators, end string
		ok                           bool
	}{
		{"complete", stepJSON, genJSON, headJSON, true},
		{"unsupported step", strings.Replace(stepJSON, "CORTEX_STEP_TYPE_CHECKPOINT", "CHECKPOINT", 1), genJSON, headJSON, false},
		{"changed project", stepJSON, genJSON, strings.Replace(headJSON, "Sample", "Other", 1), false},
		{"missing parent", strings.Replace(stepJSON, "sourceTrajectoryStepInfo", "other", 1), genJSON, headJSON, false},
		{"invalid counter", stepJSON, strings.Replace(genJSON, `"4"`, `4`, 1), headJSON, false},
		{"duplicate", stepJSON, strings.Replace(genJSON, `"4"`, `"1","inputTokens":"4"`, 1), headJSON, false},
		{"explicit output parts", stepJSON, strings.Replace(genJSON, `"inputTokens":"4"`, `"inputTokens":"4","outputTokens":"1","thinkingOutputTokens":"0","responseOutputTokens":"0"`, -1), headJSON, false},
		{"null counter", stepJSON, strings.Replace(genJSON, `"4"`, `null`, 1), headJSON, false},
		{"null retry", stepJSON, strings.Replace(genJSON, `"retryInfos":[`, `"retryInfos":[null,`, 1), headJSON, false},
		{"null step", `{"steps":[null,null]}`, genJSON, headJSON, false},
		{"malformed", `{"private":`, genJSON, headJSON, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			head := 0
			p := ServicePages{Version: Version, CascadeID: "fixture", Call: func(_ context.Context, method string, req []byte) (io.ReadCloser, error) {
				var body string
				switch method + " " + string(req) {
				case `GetCascadeTrajectory {"cascadeId":"fixture"}`:
					head++
					body = headJSON
					if head == 2 {
						body = tc.end
					}
				case `GetCascadeTrajectorySteps {"cascadeId":"fixture","stepOffset":0}`:
					body = tc.steps
				case `GetCascadeTrajectoryGeneratorMetadata {"cascadeId":"fixture","generatorMetadataOffset":0,"includeMessages":false}`:
					body = tc.generators
				case `GetCascadeTrajectorySteps {"cascadeId":"fixture","stepOffset":2}`, `GetCascadeTrajectoryGeneratorMetadata {"cascadeId":"fixture","generatorMetadataOffset":1,"includeMessages":false}`:
					body = "{}"
				default:
					t.Fatal("unexpected request")
				}
				return io.NopCloser(strings.NewReader(body)), nil
			}}
			rows, err := Read(t.Context(), "fixture", p)
			if !tc.ok {
				if err == nil || rows != nil || strings.Contains(err.Error(), "private") {
					t.Fatal("invalid input accepted or disclosed")
				}
				return
			}
			if err != nil || head != 2 || len(rows) != 2 ||
				rows[0].ID != "attempt" || !rows[0].GroupFailed || !rows[0].AttemptFailed || rows[0].Model != "" || rows[0].Counts.CacheRead != 60 ||
				rows[1].Model != "gemini-2.5-flash-lite" || rows[1].Counts.Input != 7 || rows[1].GroupFailed {
				t.Fatal("incorrect projection", err)
			}
			h, err := p.Head(t.Context())
			if err != nil || h.Project != "D:/Sample Project" {
				t.Fatal("missing workspace")
			}
		})
	}
}

func TestServiceBrowserAndAmbiguousWorkspace(t *testing.T) {
	p := ServicePages{Version: Version, CascadeID: "fixture", Call: func(_ context.Context, method string, _ []byte) (io.ReadCloser, error) {
		body := `{"trajectory":{"cascadeId":"fixture","trajectoryId":"traj","metadata":{"workspaces":[{"workspaceFolderAbsoluteUri":"file:///D:/One"},{"workspaceFolderAbsoluteUri":"file:///D:/Two"}]}}}`
		if method == "GetCascadeTrajectorySteps" {
			body = `{"steps":[{"type":"CORTEX_STEP_TYPE_BROWSER_SUBAGENT","status":"CORTEX_STEP_STATUS_ERROR","metadata":{"createdAt":"2026-01-02T00:00:00Z","modelUsage":{"outputTokens":"5","responseId":"browser"}}}]}`
		}
		return io.NopCloser(strings.NewReader(body)), nil
	}}
	if h, err := p.Head(t.Context()); err != nil || h.Project != "" {
		t.Fatal("ambiguous workspace")
	}
	s, err := p.StepPage(t.Context(), 1)
	if err != nil || len(s) != 1 || s[0].Index != 1 || s[0].Kind != "BROWSER_SUBAGENT" || !s[0].Failed || s[0].Usage == nil || s[0].Usage.OutputTokens != 5 {
		t.Fatal("browser usage lost")
	}
}

func TestServiceBoundaries(t *testing.T) {
	calls := 0
	p := ServicePages{Version: "other", CascadeID: "fixture", Call: func(context.Context, string, []byte) (io.ReadCloser, error) {
		calls++
		return nil, errors.New("private")
	}}
	if _, err := p.Head(t.Context()); err == nil || calls != 0 {
		t.Fatal("unsupported version")
	}
	p.Version = Version
	if _, err := p.Head(t.Context()); err == nil || calls != 1 || strings.Contains(err.Error(), "private") {
		t.Fatal("transport error leaked")
	}
}

func TestServiceLimits(t *testing.T) {
	raw := `{"steps":[` + strings.Repeat(`{},`, maxRows) + `{}]}`
	p := ServicePages{Version: Version, CascadeID: "fixture", Call: func(context.Context, string, []byte) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(raw)), nil
	}}
	if rows, err := p.StepPage(t.Context(), 0); !errors.Is(err, errLimit) || rows != nil {
		t.Fatal("oversized page accepted")
	}
	raw = strings.Repeat(" ", maxPageBytes) + `{}`
	if rows, err := p.GeneratorPage(t.Context(), 0); !errors.Is(err, errLimit) || rows != nil {
		t.Fatal("byte limit ignored")
	}
}
