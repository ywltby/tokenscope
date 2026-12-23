package antigravityide

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/testutil"
)

// Synthetic projection, not a claim about the on-disk format.
type fixture struct {
	Header                  Header
	Steps                   []Step
	Generators              []Generator
	heads                   int
	changed                 bool
	stepOffsets, genOffsets []int
	pages                   []int
}

func sample(t *testing.T) *fixture {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(testutil.CheckoutRoot(t), "testdata/fixtures/antigravity-ide/retries.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f fixture
	if err = json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	return &f
}
func (f *fixture) Head(context.Context) (Header, error) {
	f.heads++
	h := f.Header
	if f.changed && f.heads > 1 {
		h.Steps++
	}
	return h, nil
}
func (f *fixture) StepPage(_ context.Context, i int) ([]Step, error) {
	f.stepOffsets = append(f.stepOffsets, i)
	n := 1
	if len(f.pages) > 0 {
		n, f.pages = f.pages[0], f.pages[1:]
	}
	return f.Steps[i:min(len(f.Steps), i+n)], nil
}
func (f *fixture) GeneratorPage(_ context.Context, i int) ([]Generator, error) {
	f.genOffsets = append(f.genOffsets, i)
	return f.Generators[i:min(len(f.Generators), i+1)], nil
}
func TestProjection(t *testing.T) {
	f := sample(t)
	result, err := Read(t.Context(), "fixture", f)
	if err != nil {
		t.Fatal(err)
	}
	if len(result) != 4 || len(f.stepOffsets) != 4 || len(f.genOffsets) != 2 || f.heads != 2 {
		t.Fatalf("incomplete projection: %+v", result)
	}
	var counts model.TokenCounts
	for _, r := range result {
		counts, err = counts.CheckedAdd(r.Counts)
		if err != nil {
			t.Fatal(err)
		}
		if r.CreatedAt.Location().String() != "UTC" || r.Model != "" {
			t.Fatal("expected UTC and no invented model")
		}
	}
	if counts.Total().String() != "125" || counts.PromptTokens() != 120 || counts.Input != 13 || counts.CacheRead != 105 || counts.CacheWrite != 2 || counts.Output != 5 {
		t.Fatalf("double count: %+v", counts)
	}
	if result[0].ID != "A" || !result[0].AttemptFailed || result[0].GroupFailed || !result[0].Detailed || result[2].Detailed || result[2].CreatedAt.Hour() != 2 {
		t.Fatalf("wrong evidence: %+v", result)
	}
}
func TestIndependentPageOffsets(t *testing.T) {
	f := sample(t)
	for i := 3; i < 3990; i++ {
		f.Steps = append(f.Steps, Step{Index: i})
	}
	f.Header.Steps = len(f.Steps)
	f.pages = []int{385, 1306, 846, 999, 454}
	if _, err := Read(t.Context(), "fixture", f); err != nil {
		t.Fatal(err)
	}
	if len(f.stepOffsets) != 6 || f.stepOffsets[5] != 3990 || f.genOffsets[0] != 0 {
		t.Fatal(f.stepOffsets)
	}
}

func TestMultiStepAndIndependentGenerationPages(t *testing.T) {
	f := sample(t)
	f.Header.Steps++
	f.Header.Generators++
	f.Steps = append(f.Steps, Step{Index: 3, Source: &Source{CascadeID: "fixture", TrajectoryID: "synthetic", Step: 3}})
	f.Generators[0].StepIndices = []int{0, 3}
	f.Generators = append(f.Generators, Generator{Index: 1})
	f.pages = []int{4}
	rows, err := Read(t.Context(), "fixture", f)
	if err != nil || len(rows) != 4 || len(f.genOffsets) != 3 || f.genOffsets[2] != 2 || len(f.stepOffsets) != 2 {
		t.Fatal(rows, err)
	}
}

func TestEmptyConversation(t *testing.T) {
	f := &fixture{Header: Header{CascadeID: "fixture", TrajectoryID: "empty", Version: Version}}
	rows, err := Read(t.Context(), "fixture", f)
	if err != nil || len(rows) != 0 || len(f.genOffsets) != 1 || len(f.stepOffsets) != 1 {
		t.Fatal(err)
	}
}

func TestContextStepIsNotNecessarilyInStepIndices(t *testing.T) {
	f := sample(t)
	src := &Source{CascadeID: "fixture", TrajectoryID: "synthetic", Step: 1}
	f.Steps[1].Source = src
	if rows, err := Read(t.Context(), "fixture", f); err != nil || len(rows) != 4 {
		t.Fatal("a checkpoint can carry context without being a generated step", err)
	}
	src.Generator = 1
	if rows, err := Read(t.Context(), "fixture", f); err == nil || rows != nil {
		t.Fatal("out of range context accepted")
	}
	src.Generator = 0
	f.Steps[1].Kind = "UNKNOWN"
	if rows, err := Read(t.Context(), "fixture", f); err == nil || rows != nil {
		t.Fatal("unknown orphan reference accepted")
	}
}

func TestRejectPartial(t *testing.T) {
	for name, modify := range map[string]func(*fixture){
		"unknown version":  func(f *fixture) { f.Header.Version = "2.23.0" },
		"wrong id":         func(f *fixture) { f.Header.CascadeID = "elsewhere" },
		"changed":          func(f *fixture) { f.changed = true },
		"too big":          func(f *fixture) { f.Header.Steps = 1 << 30 },
		"truncated":        func(f *fixture) { f.Header.Steps++ },
		"tail":             func(f *fixture) { f.Header.Generators = 0 },
		"overlap":          func(f *fixture) { f.Steps[1].Index = 0 },
		"bad reverse":      func(f *fixture) { f.Steps[0].Source.Generator = 1 },
		"wrong step":       func(f *fixture) { f.Steps[0].Source.Step = 1 },
		"missing parent":   func(f *fixture) { f.Steps[0].Source = nil },
		"missing forward":  func(f *fixture) { f.Generators[0].StepIndices = nil },
		"missing identity": func(f *fixture) { f.Generators[0].RetryInfos[0].Usage.ResponseID = "" },
		"wrong total":      func(f *fixture) { f.Generators[0].Usage.InputTokens++ },
		"missing time":     func(f *fixture) { f.Steps[2].CreatedAt = "" },
		"conflicting ID":   func(f *fixture) { f.Steps[2].Usage.ResponseID = "A" },
	} {
		t.Run(name, func(t *testing.T) {
			f := sample(t)
			modify(f)
			got, err := Read(t.Context(), "fixture", f)
			if err == nil || len(got) != 0 {
				t.Fatalf("accepted incomplete data: %v %v", got, err)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	f := sample(t)
	if _, err := Read(ctx, "fixture", f); !errors.Is(err, context.Canceled) || f.heads != 0 {
		t.Fatal(err)
	}
}
