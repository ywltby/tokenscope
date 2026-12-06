package antigravity

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

const unknownPlannerFixture = "{\"type\":\"PLANNER_RESPONSE\",\"source\":\"MODEL\",\"status\":\"DONE\",\"step_index\":1,\"created_at\":\"2026-11-28T00:00:00Z\",\"input_tokens\":3}"
const unknownCheckpointFixture = "{\"type\":\"CHECKPOINT\",\"source\":\"SYSTEM\",\"status\":\"DONE\",\"step_index\":2,\"created_at\":\"2026-11-28T00:01:00Z\",\"output_tokens\":1}"

func writeAdapterFixture(t *testing.T, path, content string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAdapterDiscoversOnlyTranscriptAndAppliesNativeOnExactDigest(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	brain := filepath.Join(root, "brain")
	path := writeAdapterFixture(t, filepath.Join(brain, "sess", ".system_generated", "logs", "transcript.jsonl"), unknownPlannerFixture+"\n"+unknownCheckpointFixture)
	writeAdapterFixture(t, filepath.Join(filepath.Dir(path), "another.jsonl"), unknownPlannerFixture)
	writeAdapterFixture(t, filepath.Join(brain, "stray.jsonl"), unknownPlannerFixture)
	writeAdapterFixture(t, filepath.Join(brain, "not-transcript", "logs", "transcript.jsonl"), unknownPlannerFixture)
	source := NewAdapter(root, root, MissingWorkspace())
	found := source.Discover(nil)
	if !slices.Equal(found.Files, []string{path}) || len(found.Diagnostics) != 0 {
		t.Fatalf("exact Antigravity layout: %+v", found)
	}
	candidates, err := source.ScanNativeCandidates(path)
	if err != nil || candidates == nil || !slices.Equal(candidates.Steps(), []uint64{1}) {
		t.Fatalf("native candidates = %v %v", candidates, err)
	}
	conversations := filepath.Join(root, "conversations")
	if err := os.Mkdir(conversations, 0700); err != nil {
		t.Fatal(err)
	}
	db, err := sqliteengine.OpenReadWrite(filepath.Join(conversations, "sess.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, cmd := range []string{
		"CREATE TABLE steps(idx INTEGER,step_type INTEGER,metadata BLOB)",
		"CREATE TABLE gen_metadata(idx INTEGER,data BLOB)",
		"INSERT INTO steps VALUES(1,15,X'A201021801'),(2,15,X'A201021801')",
		"INSERT INTO gen_metadata VALUES(1,X'0A109A010D666978747572652D6D6F64656C')",
	} {
		if _, err := db.ExecContext(ctx, cmd); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	var stats sqliteengine.CaptureStats
	brainOnly := NewAdapter(brain, root, MissingWorkspace())
	denied := brainOnly.NativeProjection(path, []string{brain}, candidates, &stats)
	if _, ok := denied.Model(1); ok || stats.Attempted != 0 {
		t.Fatalf("brain-only selection consulted an unauthorized sibling: %+v %+v", denied, stats)
	}
	projected := source.NativeProjection(path, []string{root}, candidates, &stats)
	if got, ok := projected.Model(1); !ok || got != "fixture-model" || stats.Attempted != 1 {
		t.Fatalf("authorized same-transcript step: %q %v %+v %+v", got, ok, projected, stats)
	}
	out, err := source.ParseFile(path)
	if err != nil || len(out.Events) != 2 || out.ContentSHA256 == nil || out.Events[0].SourcePath != strings.ToLower(path) {
		t.Fatalf("parse from original bytes: %+v %v", out, err)
	}
	if !ApplyNativeProjection(&out, candidates, projected) || out.Events[0].Model != "fixture-model" || out.Events[1].Model != model.UnknownModel {
		t.Fatalf("native model changed unrelated request/checkpoint or was not applied: %+v", out.Events)
	}
	otherPath := writeAdapterFixture(t, filepath.Join(brain, "other-session", ".system_generated", "logs", "transcript.jsonl"), unknownPlannerFixture+"\n"+unknownCheckpointFixture)
	other, err := source.ParseFile(otherPath)
	if err != nil {
		t.Fatal(err)
	}
	otherCandidates, err := source.ScanNativeCandidates(otherPath)
	if err != nil || candidates.Digest() != otherCandidates.Digest() {
		t.Fatalf("fixture must have equal transcript bytes but a different session: %+v %v", otherCandidates, err)
	}
	if ApplyNativeProjection(&other, otherCandidates, projected) || other.Events[0].Model != model.UnknownModel {
		t.Fatalf("a projection from another session was accepted for identical raw bytes: %+v", other.Events)
	}
	writeAdapterFixture(t, path, unknownPlannerFixture+"\n"+unknownCheckpointFixture+"\n")
	changed, err := source.ParseFile(path)
	if err != nil || ApplyNativeProjection(&changed, candidates, projected) || changed.Events[0].Model != model.UnknownModel {
		t.Fatalf("a stale SHA authorized application to replaced bytes: %+v %v", changed, err)
	}
}

func TestAdapterRejectsOutOfScopeBeforeParsing(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	outside := filepath.Join(root, "external")
	driverRoot := filepath.Join(root, "isolated")
	if err := os.Mkdir(driverRoot, 0700); err != nil {
		t.Fatal(err)
	}
	transcript := writeAdapterFixture(t, filepath.Join(outside, "brain", "s", ".system_generated", "logs", "transcript.jsonl"), unknownPlannerFixture)
	s := NewAdapter(outside, driverRoot, MissingWorkspace())
	if found := s.Discover(nil); len(found.Files) != 0 {
		t.Fatalf("outside transcript discovered: %+v", found)
	}
	got, err := s.ParseFile(transcript)
	if err == nil || got.Stats.IOErrors != 1 || len(got.Events) != 0 || got.ContentSHA256 != nil {
		t.Fatalf("outside transcript reached parser: %+v %v", got, err)
	}
}
