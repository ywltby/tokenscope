package report

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelid"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/source/qoder"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func testQoderKey(seed byte) []byte {
	key := make([]byte, 32)
	for i := range key {
		key[i] = seed + byte(i*5)
	}
	return key
}

func writeQoderStateFixture(t *testing.T, projectsRoot, slug, sessionID string, key []byte, projectRoot string, workspaceDirs []string, transcriptCWD string, revision int64, updatedAt string, input, write, read, output uint64) string {
	t.Helper()
	projectDir := filepath.Join(projectsRoot, slug)
	sessionDir := filepath.Join(projectDir, sessionID)
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if transcriptCWD != "" {
		line, _ := json.Marshal(map[string]any{"cwd": transcriptCWD})
		if err := os.WriteFile(filepath.Join(projectDir, sessionID+".jsonl"), append(line, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	normRoot, err := qoder.NormalizeProjectRoot(projectRoot)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(normRoot))
	aad, _ := json.Marshal(struct {
		SessionID   string `json:"sessionId"`
		ProjectHash string `json:"projectHash"`
		SegmentKey  string `json:"segmentKey,omitempty"`
	}{sessionID, hex.EncodeToString(sum[:]), "s0"})
	plain, _ := json.Marshal(map[string]any{
		"updatedAt": updatedAt,
		"latest": map[string]any{
			"input_tokens": input, "cache_creation_input_tokens": write,
			"cache_read_input_tokens": read, "output_tokens": output,
		},
		"total": map[string]any{
			"input_tokens": input, "cache_creation_input_tokens": write,
			"cache_read_input_tokens": read, "output_tokens": output,
		},
		"credits": map[string]any{"byModel": map[string]any{"qfmodel": map[string]any{"count": 1}}},
	})
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, 12)
	for i := range nonce {
		nonce[i] = byte(i + 1)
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
		"revision":             revision,
		"createdAt":            "2026-12-20T00:00:00Z",
		"updatedAt":            updatedAt,
		"workspaceDirectories": workspaceDirs,
		"items":                map[string]any{"s0": item},
	})
	statePath := filepath.Join(sessionDir, "state.json")
	if err := os.WriteFile(statePath, doc, 0o600); err != nil {
		t.Fatal(err)
	}
	return statePath
}

func qoderSettings(enabled bool) settings.Settings {
	return settings.Settings{Sources: settings.AgentSources{
		Qoder:   &settings.SourceConfig{Enabled: enabled, AutoDiscover: true},
		QoderCN: &settings.SourceConfig{Enabled: enabled, AutoDiscover: true},
	}}
}

func TestQoderCacheTracksOnlyRequiredInputs(t *testing.T) {
	for _, app := range []model.AgentKind{model.Qoder, model.QoderCN} {
		t.Run(app.String(), func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			projects := filepath.Join(root, "projects")
			key := testQoderKey(21)
			ring, err := qoder.NewStaticKeyRing(key)
			if err != nil {
				t.Fatal(err)
			}
			svc := NewService(ServiceConfig{})
			defer svc.Close()
			opts := SummaryOptions{
				DataDir: filepath.Join(root, "data"), Settings: qoderSettings(true), By: aggregate.ByAgent,
				SourcePlans: []SourcePlan{{Agent: app, Root: projects}}, RequireNewRound: true,
			}
			const repo = `C:\repo`
			const updated = "2026-12-25T08:00:00Z"
			start := time.Date(2026, 12, 25, 8, 0, 0, 100000, time.UTC)
			stamp := func(path string, ts time.Time) {
				t.Helper()
				if err := os.Chtimes(path, ts, ts); err != nil {
					t.Fatal(err)
				}
			}
			write := func(rev int64, input uint64) string {
				t.Helper()
				return writeQoderStateFixture(t, projects, "p", "direct", key, repo, []string{repo}, "", rev, updated, input, 0, 0, 0)
			}
			check := func(keys *qoder.KeyRing, want string, fault SourceFaultKind) {
				t.Helper()
				rep, err := svc.Summary(qoder.WithKeyRing(t.Context(), keys), opts)
				if err != nil {
					t.Fatal(err)
				}
				defer svc.Release(rep.QueryID)
				faults := append(rep.QoderDiagnostics, rep.QoderCNDiagnostics...)
				if rep.Totals.Requests != 2 || rep.Totals.Tokens.Total().String() != want ||
					(fault == "" && len(faults) != 0) || (fault != "" && (len(faults) != 1 || faults[0].Kind != fault)) {
					t.Errorf("want %s tokens and fault %q, got %s tokens, %d requests, %+v", want, fault, rep.Totals.Tokens.Total(), rep.Totals.Requests, faults)
				}
			}
			stamp(write(1, 100), start)
			writeQoderStateFixture(t, projects, "p", "fallback", key, repo, nil, repo, 1, updated, 20, 0, 0, 0)
			companion := filepath.Join(projects, "p", "fallback.jsonl")
			stamp(companion, start)
			check(ring, "120", "")

			// Keep the sizes and whole milliseconds identical for both rewrites.
			next := start.Add(300 * time.Microsecond)
			stamp(write(2, 200), next)
			check(ring, "220", "")
			// A new companion can supply request evidence even with an existing workspace.
			if err := os.WriteFile(filepath.Join(projects, "p", "direct.jsonl"), []byte("{}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			check(nil, "220", FaultQoderKeyMissing)
			check(ring, "220", "")
			check(nil, "220", "")
			if err := os.WriteFile(companion, []byte("{\"cwd\":\"C:\\\\else\"}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			stamp(companion, next)
			check(ring, "220", FaultQoderDecryption)
			check(ring, "220", FaultQoderDecryption)
		})
	}
}

func TestQoderBadRecordsAndFaultIsolation(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	key := testQoderKey(31)
	ring, err := qoder.NewStaticKeyRing(key)
	if err != nil {
		t.Fatal(err)
	}
	ctx := qoder.WithKeyRing(t.Context(), ring)
	opts := SummaryOptions{DataDir: filepath.Join(root, "data"), Settings: qoderSettings(true), RequireNewRound: true}
	for _, app := range []model.AgentKind{model.Qoder, model.QoderCN} {
		projects := filepath.Join(root, app.String(), "projects")
		opts.SourcePlans = append(opts.SourcePlans, SourcePlan{Agent: app, Root: projects})
		write := func(id string, input, output uint64) string {
			t.Helper()
			return writeQoderStateFixture(t, projects, "p", id, key, `C:\repo`, []string{`C:\repo`}, "", 1,
				"2026-12-25T08:00:00Z", input, 0, 0, output)
		}
		write("valid", 10, 1)
		write("zero", 0, 0)
		write("overflow", math.MaxUint64, 1)
		if err := os.WriteFile(write("invalid", 1, 0), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	svc := NewService(ServiceConfig{})
	defer svc.Close()
	for _, plan := range opts.SourcePlans {
		filtered := opts
		filtered.Agent = &plan.Agent
		snap, err := svc.CollectSnapshot(ctx, filtered)
		if err != nil || len(snap.Sources) != 1 || !snap.RetryRequired {
			t.Fatalf("scan=%+v err=%v", snap, err)
		}
		stats := snap.Sources[0].Stats
		if stats.LinesSeen != 4 || stats.BadLines != 2 || stats.IOErrors != 0 || stats.SkippedZeroUsage != 1 || stats.Events != 1 {
			t.Errorf("%s stats=%+v", plan.Agent, stats)
		}
	}
	rows, err := svc.SourceStatuses(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if !isQoderAgent(row.Agent) {
			continue
		}
		if len(row.Diagnostics) != 2 || row.QoderRuntimeRevision == 0 {
			t.Fatalf("lost diagnostics on filtered scan: %+v", row)
		}
		for _, fault := range row.Diagnostics {
			if fault.Kind != FaultQoderMalformed || !strings.Contains(fault.Path, filepath.Join(row.Agent.String(), "projects")) {
				t.Fatalf("wrong diagnostic for %s: %+v", row.Agent, fault)
			}
		}
	}
}

func TestQoderCollectionGrowthCacheHitAndDiagnostics(t *testing.T) {
	key := testQoderKey(23)
	ring, err := qoder.NewStaticKeyRing(key)
	if err != nil {
		t.Fatal(err)
	}
	ctx := qoder.WithKeyRing(t.Context(), ring)

	root := testutil.RecycledTempDir(t)
	qProjects := filepath.Join(root, "qoder", "projects")
	cnProjects := filepath.Join(root, "qoder-cn", "projects")
	_ = writeQoderStateFixture(t, qProjects, "-repo", "sess-shared", key, `C:\work\repo`, nil, `C:\work\repo`, 1, "2026-12-25T08:00:00Z", 500, 10, 200, 40)
	_ = writeQoderStateFixture(t, qProjects, "-repo", "sess-zero", key, `C:\work\repo`, []string{`C:\work\repo`}, "", 1, "2026-12-25T08:00:00Z", 0, 0, 0, 0)
	_ = writeQoderStateFixture(t, cnProjects, "-repo", "sess-shared", key, `C:\work\repo`, []string{`C:\work\repo`}, "", 1, "2026-12-25T09:00:00Z", 300, 0, 100, 25)

	opts := SummaryOptions{
		DataDir:  filepath.Join(root, "data"),
		By:       aggregate.ByModel,
		Settings: qoderSettings(true),
		SourcePlans: []SourcePlan{
			{Agent: model.Qoder, Root: qProjects},
			{Agent: model.QoderCN, Root: cnProjects},
		},
	}

	svc := NewService(ServiceConfig{})
	defer svc.Close()

	// 1. Initial scan collects both Qoder and Qoder CN, skips zero usage, unpriced ModelMissing.
	rep, err := svc.Summary(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Totals.Requests != 2 || rep.Totals.Tokens.Total().String() != "875" || rep.Totals.TotalCostUSD != nil || !rep.Totals.UnknownPricing {
		t.Fatalf("unexpected totals: %+v", rep.Totals)
	}
	if len(rep.DataGroups()) != 1 || rep.DataGroups()[0].Key != modelid.RouteKey("qfmodel") {
		t.Fatalf("expected unpriced route key, got %+v", rep.DataGroups())
	}
	page, err := svc.QueryEvents(ctx, rep.QueryID, query.EventFilter{})
	// Neither ledger has request evidence. No cumulative pseudo-requests.
	if err != nil || page.Total != 0 || len(page.Rows) != 0 {
		t.Fatalf("events=%+v err=%v", page, err)
	}

	// 2. Matching state.json + .jsonl stamp reuses history without calling key ring.
	emptyRing, _ := qoder.NewStaticKeyRing()
	cachedRep, err := svc.Summary(qoder.WithKeyRing(t.Context(), emptyRing), opts)
	if err != nil || cachedRep.Totals.Requests != 2 || cachedRep.Totals.Tokens.Total().String() != "875" || len(cachedRep.QoderDiagnostics) != 0 {
		t.Fatalf("cache hit failed: rep=%+v err=%v", cachedRep, err)
	}

	// 3. Resumed session grows tokens + updatedAt: updates in place without duplicating request count.
	time.Sleep(20 * time.Millisecond)
	writeQoderStateFixture(t, qProjects, "-repo", "sess-shared", key, `C:\work\repo`, nil, `C:\work\repo`, 2, "2026-12-25T10:00:00Z", 900, 10, 400, 80)
	grown, err := svc.Summary(ctx, opts)
	if err != nil || grown.Totals.Requests != 2 || grown.Totals.Tokens.Total().String() != "1315" {
		t.Fatalf("session growth failed: totals=%+v err=%v", grown.Totals, err)
	}

	// 4. Tampered/wrong key failure emits FaultQoderDecryption in Summary + SourceStatuses while preserving accepted 1315 tokens.
	_ = writeQoderStateFixture(t, qProjects, "-repo", "sess-broken", testQoderKey(99), `C:\work\repo`, []string{`C:\work\repo`}, "", 1, "2026-12-25T11:00:00Z", 99, 0, 0, 1)
	faulted, err := svc.Summary(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if faulted.Totals.Requests != 2 || faulted.Totals.Tokens.Total().String() != "1315" {
		t.Fatalf("faulted scan corrupted accepted totals: %+v", faulted.Totals)
	}
	if !slices.ContainsFunc(faulted.QoderDiagnostics, func(f SourceFault) bool { return f.Kind == FaultQoderDecryption }) || faulted.QoderRuntimeRevision == 0 {
		t.Fatalf("missing Qoder decryption diagnostic: %+v rev=%d", faulted.QoderDiagnostics, faulted.QoderRuntimeRevision)
	}
	statuses, err := svc.SourceStatuses(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	var qStatus *SourceStatus
	for i := range statuses {
		if statuses[i].Agent == model.Qoder {
			qStatus = &statuses[i]
		}
	}
	if qStatus == nil || qStatus.QoderRuntimeRevision != faulted.QoderRuntimeRevision ||
		!slices.ContainsFunc(qStatus.Diagnostics, func(f SourceFault) bool { return f.Kind == FaultQoderDecryption }) {
		t.Fatalf("SourceStatuses did not reflect nested Qoder fault: %+v", qStatus)
	}

	// 5. Disabling Qoder in settings stops reading while DisabledApps hides from summary and history stays intact.
	disabledOpts := opts
	disabledOpts.Settings.Sources.Qoder = &settings.SourceConfig{Enabled: false}
	disabledOpts.DisabledApps.Set(model.Qoder, true)
	hidden, err := svc.Summary(ctx, disabledOpts)
	if err != nil || hidden.Totals.Requests != 1 || hidden.Totals.Tokens.Total().String() != "325" {
		t.Fatalf("disabled Qoder should leave only Qoder CN (325): %+v err=%v", hidden.Totals, err)
	}
	restored, err := svc.Summary(ctx, opts)
	if err != nil || restored.Totals.Requests != 2 || restored.Totals.Tokens.Total().String() != "1315" {
		t.Fatalf("re-enabling Qoder lost saved history: %+v err=%v", restored.Totals, err)
	}
}

func TestQoderConflictingCopyPreservesAcceptedUsage(t *testing.T) {
	key := testQoderKey(41)
	ring, err := qoder.NewStaticKeyRing(key)
	if err != nil {
		t.Fatal(err)
	}
	ctx := qoder.WithKeyRing(t.Context(), ring)
	root := testutil.RecycledTempDir(t)
	qProjects := filepath.Join(root, "qoder", "projects")
	_ = writeQoderStateFixture(t, qProjects, "-repo", "sess-1", key, `C:\work\repo`, []string{`C:\work\repo`}, "", 2, "2026-12-25T10:00:00Z", 500, 10, 200, 40)

	opts := SummaryOptions{
		DataDir:     filepath.Join(root, "data"),
		By:          aggregate.ByAgent,
		Settings:    qoderSettings(true),
		SourcePlans: []SourcePlan{{Agent: model.Qoder, Root: qProjects}},
	}
	svc := NewService(ServiceConfig{})
	defer svc.Close()

	initial, err := svc.Summary(ctx, opts)
	if err != nil || initial.Totals.Requests != 1 || initial.Totals.Tokens.Total().String() != "550" {
		t.Fatalf("initial=%+v err=%v", initial.Totals, err)
	}

	conflictCopy := writeQoderStateFixture(t, qProjects, "-repo-copy", "sess-1", key, `C:\work\repo`, []string{`C:\work\repo`}, "", 2, "2026-12-25T10:00:00Z", 50, 0, 0, 5)
	wantPath := strings.ToLower(filepath.Clean(conflictCopy))
	opts.RequireNewRound = true
	for i := range 2 {
		conflicted, err := svc.Summary(ctx, opts)
		if err != nil || conflicted.Totals.Requests != 1 || conflicted.Totals.Tokens.Total().String() != "550" {
			t.Fatalf("conflict altered accepted totals: %+v err=%v", conflicted.Totals, err)
		}
		if !slices.ContainsFunc(conflicted.QoderDiagnostics, func(f SourceFault) bool {
			return f.Kind == FaultQoderConflict && strings.EqualFold(f.Path, wantPath)
		}) {
			t.Fatalf("round %d: missing FaultQoderConflict for %s: %+v", i, wantPath, conflicted.QoderDiagnostics)
		}
	}
}
