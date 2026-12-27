package qoder

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func testMasterKey(seed byte) []byte {
	key := make([]byte, masterKeySize)
	for i := range key {
		key[i] = seed + byte(i*3)
	}
	return key
}

func formatByteLiteral(key []byte) string {
	parts := make([]string, len(key))
	for i, b := range key {
		parts[i] = fmt.Sprintf("%d", b)
	}
	return "Uint8Array.from([" + strings.Join(parts, ",") + "])"
}

func writeSyntheticRuntime(t *testing.T, root, version string, decoy, realKey []byte) string {
	t.Helper()
	workerDir := filepath.Join(root, ".qoder-versions", version, "resources", "app.asar.unpacked", "node_modules", "@qoder-ai", "qoder-agent-sdk", "dist", "_worker")
	if err := os.MkdirAll(workerDir, 0o700); err != nil {
		t.Fatal(err)
	}
	name := "qoder-worker-runtime.test.mjs"
	runtimeInfo := fmt.Sprintf(`{"entrypoint":%q}`, name)
	if err := os.WriteFile(filepath.Join(workerDir, "runtime-info.json"), []byte(runtimeInfo), 0o600); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("const ignored = %s;\nconst pad = %q;\nclass SessionStateDecryptionError extends Error {}\nconst key = %s;\n",
		formatByteLiteral(decoy), strings.Repeat("x", 128), formatByteLiteral(realKey))
	path := filepath.Join(workerDir, name)
	if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func sealSegment(t *testing.T, key []byte, sessionID, projectRoot, segmentKey string, plain any) json.RawMessage {
	t.Helper()
	projectHash, err := ProjectHash(projectRoot)
	if err != nil {
		t.Fatal(err)
	}
	aad, err := sessionStateAAD(sessionID, projectHash, segmentKey)
	if err != nil {
		t.Fatal(err)
	}
	rawPlain, err := json.Marshal(plain)
	if err != nil {
		t.Fatal(err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, stateNonceSize)
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	sealed := aead.Seal(nil, nonce, rawPlain, aad)
	ct := sealed[:len(sealed)-stateTagSize]
	tag := sealed[len(sealed)-stateTagSize:]
	item := map[string]string{
		"c": "v1",
		"u": "",
		"n": base64.StdEncoding.EncodeToString(nonce),
		"p": base64.StdEncoding.EncodeToString(ct),
		"t": base64.StdEncoding.EncodeToString(tag),
	}
	out, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func writeEncryptedState(t *testing.T, projectsRoot, slug, sessionID string, key []byte, projectRoot string, workspaceDirs []string, transcriptLines []string, segmentKey string, plain map[string]any, extraItems map[string]json.RawMessage) string {
	t.Helper()
	projectDir := filepath.Join(projectsRoot, slug)
	sessionDir := filepath.Join(projectDir, sessionID)
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if len(transcriptLines) > 0 {
		transcript := filepath.Join(projectDir, sessionID+".jsonl")
		if err := os.WriteFile(transcript, []byte(strings.Join(transcriptLines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	items := map[string]json.RawMessage{}
	for k, v := range extraItems {
		items[k] = v
	}
	if segmentKey != "" && plain != nil {
		items[segmentKey] = sealSegment(t, key, sessionID, projectRoot, segmentKey, plain)
	}
	doc := map[string]any{
		"sessionId":            sessionID,
		"revision":             int64(7),
		"createdAt":            "2026-12-20T01:00:00Z",
		"updatedAt":            "2026-12-20T02:00:00Z",
		"workspaceDirectories": workspaceDirs,
		"items":                items,
	}
	rawDoc, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(sessionDir, "state.json")
	if err := os.WriteFile(statePath, rawDoc, 0o600); err != nil {
		t.Fatal(err)
	}
	return statePath
}

func TestDiscoverAndMissingDirectory(t *testing.T) {
	base := testutil.RecycledTempDir(t)
	missing := filepath.Join(base, "absent")
	res, err := Discover(AppQoder, missing, nil, "")
	if err != nil || len(res.Files) != 0 {
		t.Fatalf("missing dir got files=%v err=%v", res.Files, err)
	}

	projects := filepath.Join(base, "projects")
	valid := filepath.Join(projects, "-repo-a", "sess-1", "state.json")
	shallow := filepath.Join(projects, "-repo-a", "state.json")
	deep := filepath.Join(projects, "-repo-a", "sess-1", "subagents", "state.json")
	otherFile := filepath.Join(projects, "-repo-a", "sess-1.jsonl")
	for _, p := range []string{valid, shallow, deep, otherFile} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	ledger := discovery.NewDirVisitLedger(true)
	res, err = Discover(AppQoder, projects, ledger, "")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Files, []string{valid}) {
		t.Fatalf("Discover files = %v, want [%s]", res.Files, valid)
	}

	// Duplicate claim of the same projects dir on the same app is deduplicated cleanly.
	dupRes, err := Discover(AppQoder, projects, ledger, "")
	if err != nil || len(dupRes.Files) != 0 {
		t.Fatalf("duplicate claim returned %v / %v", dupRes.Files, err)
	}
}

func TestNoHostLookupDuringTests(t *testing.T) {
	// Fail before any lookup, even when the test binary lacks the acceptance tag.
	if localInstallAllowed {
		t.Fatal("test binaries must disable host discovery")
	}
	for _, app := range []App{AppQoder, AppQoderCN} {
		ring, err := PrepareKeyRing(t.Context(), app, LocalInstallation, "")
		if err != nil || len(ring.sources) != 0 || len(ring.keys) != 0 {
			t.Fatalf("%s: test process must have no host sources, err=%v", app, err)
		}
	}
}

func TestWorkspaceFailureDoesNotAuthorizeTranscript(t *testing.T) {
	key := testMasterKey(49)
	ring, err := NewStaticKeyRing(key)
	if err != nil {
		t.Fatal(err)
	}
	path := writeEncryptedState(t, testutil.RecycledTempDir(t), "p", "s", key, `C:\repo`,
		[]string{`C:\different`}, []string{`{"cwd":"C:\\repo"}`}, "s0",
		map[string]any{"latest": TokenUsage{InputTokens: 1}, "total": TokenUsage{InputTokens: 2}}, nil)
	if _, err := DecryptSessionFile(t.Context(), AppQoder, path, "", "", ring); !errors.Is(err, ErrDecryptionFailed) {
		t.Fatalf("must not recover a conflicting workspace via the transcript: %v", err)
	}
}

func TestSessionRejectsChangedInput(t *testing.T) {
	key := testMasterKey(92)
	ring, err := NewStaticKeyRing(key)
	if err != nil {
		t.Fatal(err)
	}
	root := testutil.RecycledTempDir(t)
	path := writeEncryptedState(t, root, "p", "s", key, `C:\repo`,
		nil, []string{`{"cwd":"C:\\repo"}`}, "s0",
		map[string]any{"latest": TokenUsage{InputTokens: 1}, "total": TokenUsage{InputTokens: 2}}, nil)
	if in, err := openSession(path, root, filepath.Join(root, "outside")); err == nil {
		in.close()
		t.Fatal("accepted path outside the acceptance root")
	}
	for _, target := range []string{path, transcriptPath(path)} {
		t.Run(filepath.Base(target), func(t *testing.T) {
			in, err := openSession(path, root, "")
			if err != nil {
				t.Fatal(err)
			}
			defer in.close()
			if _, err := in.openTranscript(); err != nil {
				t.Fatal(err)
			}
			// Appended whitespace preserves both formats but changes the observed size.
			f, err := os.OpenFile(target, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			_, err = f.WriteString("\n")
			if err := errors.Join(err, f.Close()); err != nil {
				t.Fatal(err)
			}
			adapter := Adapter{app: AppQoder, keys: ring}
			if _, err := adapter.read(t.Context(), in, ""); err == nil {
				t.Fatal("accepted a changed input")
			}
		})
	}
}

func TestAdapterSkipsMalformedInputsBeforeRuntimeLookup(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	path := writeEncryptedState(t, root, "p", "s", testMasterKey(23), `C:\repo`, []string{`C:\repo`}, nil, "", nil, nil)
	adapter, err := NewAdapter(model.Qoder, root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := adapter.ParseFile(t.Context(), root, path, "")
	if !errors.Is(err, ErrMalformedState) || res.Stats.BadLines != 1 || res.Fingerprint != "" || adapter.keys != nil {
		t.Errorf("invalid state: stats=%+v prepared=%t err=%v", res.Stats, adapter.keys != nil, err)
	}
	writeEncryptedState(t, root, "p", "s", testMasterKey(23), `C:\repo`, []string{`C:\repo`}, nil, "", nil,
		map[string]json.RawMessage{"s0": json.RawMessage(`{"c":"v1","u":"","n":"!","p":"","t":""}`)})
	res, err = adapter.ParseFile(t.Context(), root, path, "")
	if !errors.Is(err, ErrMalformedState) || res.Stats.BadLines != 1 || res.Stats.IOErrors != 0 || res.Fingerprint != "" {
		t.Errorf("invalid segment: stats=%+v err=%v", res.Stats, err)
	}
}

func TestSessionInputsRejectHardLinks(t *testing.T) {
	key := testMasterKey(57)
	ring, err := NewStaticKeyRing(key)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"state", "transcript"} {
		t.Run(name, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			state := writeEncryptedState(t, root, "p", "s", key, `C:\repo`, nil,
				[]string{`{"cwd":"C:\\repo"}`}, "s0", map[string]any{
					"latest": TokenUsage{InputTokens: 1}, "total": TokenUsage{InputTokens: 2},
				}, nil)
			target := state
			if name == "transcript" {
				target = filepath.Join(root, "p", "s.jsonl")
			}
			if err := os.Link(target, filepath.Join(root, "peer")); err != nil {
				t.Fatal(err)
			}
			if _, err := DecryptSessionFile(t.Context(), AppQoderCN, state, "", "", ring); err == nil {
				t.Fatal("accepted a session through a multi-linked file")
			}
		})
	}
}

func TestExtractMasterKeyAndScopeIsolation(t *testing.T) {
	decoy := testMasterKey(1)
	realKey := testMasterKey(40)
	installRoot := testutil.RecycledTempDir(t)
	writeSyntheticRuntime(t, installRoot, "0.6.8", decoy, realKey)

	ring, err := NewKeyRing(AppQoder, installRoot)
	if err != nil {
		t.Fatal(err)
	}
	projects := filepath.Join(testutil.RecycledTempDir(t), "projects")
	statePath := writeEncryptedState(t, projects, "proj", "s-1", realKey, `C:\Users\Demo\repo`,
		[]string{`C:\Users\Demo\repo`}, nil, "s0",
		map[string]any{
			"updatedAt":       "2026-12-25T10:00:00Z",
			"latest":          map[string]any{"input_tokens": 100, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 25, "output_tokens": 15},
			"latestRequestId": "req-1",
			"total":           map[string]any{"input_tokens": 500, "cache_creation_input_tokens": 20, "cache_read_input_tokens": 200, "output_tokens": 80},
			"credits":         map[string]any{"byModel": map[string]any{"qfmodel": map[string]any{"count": 1}}},
		}, nil)

	// InjectedOnly must refuse default host lookup when no key ring is injected.
	injectedRing, err := PrepareKeyRing(t.Context(), AppQoder, InjectedOnly, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecryptSessionFile(t.Context(), AppQoder, statePath, "", "", injectedRing); !errors.Is(err, ErrMasterKeyUnavailable) {
		t.Fatalf("InjectedOnly err = %v, want ErrMasterKeyUnavailable", err)
	}

	// AcceptanceFixture resolves keys ONLY inside acceptanceRoot/sources/qoder-install.
	accRoot := testutil.RecycledTempDir(t)
	accInstall := filepath.Join(accRoot, "sources", "qoder-install")
	writeSyntheticRuntime(t, accInstall, "0.6.8", decoy, realKey)
	accProjects := filepath.Join(accRoot, "sources", "qoder", "projects")
	accState := writeEncryptedState(t, accProjects, "proj", "s-1", realKey, `C:\acceptance\workspace\repo`,
		nil, []string{`{"cwd":"C:\\acceptance\\workspace\\repo"}`}, "s0",
		map[string]any{
			"updatedAt":       "2026-12-25T10:00:00Z",
			"latest":          map[string]any{"input_tokens": 10, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0, "output_tokens": 5},
			"latestRequestId": "req-1",
			"total":           map[string]any{"input_tokens": 100, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 40, "output_tokens": 25},
		}, nil)

	accRing, err := PrepareKeyRing(t.Context(), AppQoder, AcceptanceFixture, accRoot)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := DecryptSessionFile(t.Context(), AppQoder, accState, "", accRoot, accRing)
	if err != nil {
		t.Fatalf("AcceptanceFixture decrypt failed: %v", err)
	}
	if sess.Usage.Total.InputTokens != 100 || sess.Usage.Total.CacheReadInputTokens != 40 {
		t.Fatalf("unexpected totals: %+v", sess.Usage.Total)
	}

	// Explicit key ring decrypts normally and checks ParseSession rules.
	got, err := DecryptSessionFile(WithKeyRing(t.Context(), ring), AppQoder, statePath, "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	ev, ok, err := ParseSession(got)
	if err != nil || !ok {
		t.Fatalf("ParseSession got ok=%t err=%v", ok, err)
	}
	if ev.Agent != model.Qoder || ev.Model != "qfmodel" || !ev.ModelMissing {
		t.Fatalf("internal qfmodel must map to ModelMissing: %+v", ev)
	}
	if ev.InputTokens != 300 || ev.OutputTokens != 80 || ev.CacheWriteTokens != 20 || ev.CacheReadTokens != 200 {
		t.Fatalf("unexpected normalized buckets: %+v", ev)
	}
	if ev.Project != "C:/Users/Demo/repo" || !ev.TS.Equal(time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("unexpected metadata: project=%q ts=%s", ev.Project, ev.TS)
	}
}

func TestParseAndErrorTolerance(t *testing.T) {
	key := testMasterKey(77)
	otherKey := testMasterKey(99)
	ring, err := NewStaticKeyRing(key)
	if err != nil {
		t.Fatal(err)
	}
	root := testutil.RecycledTempDir(t)
	projects := filepath.Join(root, "projects")

	// 1. Companion non-usage encrypted segment alongside s0 usage + cwd transcript fallback + CN agent.
	nonUsage := sealSegment(t, key, "cn-s1", `D:\work\cn`, "remote-artifact-registry-v1", map[string]any{"records": []any{}, "version": 1})
	cnState := writeEncryptedState(t, projects, "cn-proj", "cn-s1", key, `D:\work\cn`, nil,
		[]string{`not json`, `{"cwd":"D:\\other\\wrong"}`, `{"directories":["D:\\work\\cn"]}`}, "s0",
		map[string]any{
			"updatedAt": "",
			"latest":    map[string]any{"input_tokens": 10, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 15, "output_tokens": 2},
			"total":     map[string]any{"input_tokens": 20, "cache_creation_input_tokens": 5, "cache_read_input_tokens": 50, "output_tokens": 10},
			"credits":   map[string]any{"byModel": map[string]any{"dfmodel": map[string]any{}, "qfmodel": map[string]any{}}},
		}, map[string]json.RawMessage{"remote-artifact-registry-v1": nonUsage})
	sess, err := DecryptSessionFile(t.Context(), AppQoderCN, cnState, "", "", ring)
	if err != nil {
		t.Fatalf("CN decrypt failed: %v", err)
	}
	ev, ok, err := ParseSession(sess)
	if err != nil || !ok {
		t.Fatalf("CN parse failed: ok=%t err=%v", ok, err)
	}
	if ev.Agent != model.QoderCN || ev.InputTokens != 0 || ev.CacheReadTokens != 50 || ev.CacheWriteTokens != 5 || ev.OutputTokens != 10 {
		t.Fatalf("CN floor normalization / agent mismatch: %+v", ev)
	}
	if !ev.ModelMissing || ev.Model != "dfmodel\nqfmodel" {
		t.Fatalf("multi-alias credits must be ModelMissing: %+v", ev)
	}
	if !ev.TS.Equal(time.Date(2026, 12, 20, 2, 0, 0, 0, time.UTC)) {
		t.Fatalf("expected doc.UpdatedAt fallback, got %s", ev.TS)
	}

	// 2. Real single concrete non-internal model in byModel is preserved cleanly.
	concreteState := writeEncryptedState(t, projects, "proj-c", "s-concrete", key, `D:\work\cn`, []string{`D:\work\cn`}, nil, "s0",
		map[string]any{
			"updatedAt": "2026-12-21T03:00:00Z",
			"latest":    map[string]any{"input_tokens": 1, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0, "output_tokens": 1},
			"total":     map[string]any{"input_tokens": 10, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0, "output_tokens": 5},
			"credits":   map[string]any{"byModel": map[string]any{"claude-sonnet-4-5": map[string]any{"count": 1}}},
		}, nil)
	sessConcrete, err := DecryptSessionFile(t.Context(), AppQoder, concreteState, "", "", ring)
	if err != nil {
		t.Fatal(err)
	}
	evConcrete, ok, err := ParseSession(sessConcrete)
	if err != nil || !ok || evConcrete.ModelMissing || evConcrete.Model != "claude-sonnet-4-5" {
		t.Fatalf("concrete model lost: %+v ok=%t err=%v", evConcrete, ok, err)
	}

	// 3. Route labels are observable but must never participate in pricing.
	for _, alias := range []string{"dfmodel", "gfmodel", "qfmodel", "hmodel", "qmodel_latest", "qmodel_latest_preview", "auto", "fast", "<synthetic>", "unknown"} {
		want := modelLabel(alias)
		if want == "" {
			want = model.UnknownModel
		}
		if raw, missing := sessionModel(json.RawMessage(fmt.Sprintf(`{"byModel":{%q:{}}}`, alias)), nil); !missing || raw != want {
			t.Errorf("alias %q -> (%q, %t), want %s unpriced", alias, raw, missing, want)
		}
	}
	// 4. Zero-total session is skipped cleanly (no event emitted).
	zeroState := writeEncryptedState(t, projects, "proj-z", "s-zero", key, `D:\work\z`, []string{`D:\work\z`}, nil, "s0",
		map[string]any{
			"updatedAt": "2026-12-21T03:00:00Z",
			"latest":    map[string]any{"input_tokens": 0, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0, "output_tokens": 0},
			"total":     map[string]any{"input_tokens": 0, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0, "output_tokens": 0},
		}, nil)
	sessZero, err := DecryptSessionFile(t.Context(), AppQoder, zeroState, "", "", ring)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := ParseSession(sessZero); err != nil || ok {
		t.Fatalf("zero session must skip: ok=%t err=%v", ok, err)
	}

	// 5. Wrong key / tampered ciphertext fails with ErrDecryptionFailed; missing transcript/root fails with ErrProjectRootUnavailable.
	wrongRing, _ := NewStaticKeyRing(otherKey)
	if _, err := DecryptSessionFile(t.Context(), AppQoder, concreteState, "", "", wrongRing); !errors.Is(err, ErrDecryptionFailed) {
		t.Fatalf("wrong key err = %v, want ErrDecryptionFailed", err)
	}
	noRootState := writeEncryptedState(t, projects, "proj-n", "s-noroot", key, `D:\work\n`, nil, nil, "s0",
		map[string]any{
			"updatedAt": "2026-12-21T03:00:00Z",
			"latest":    map[string]any{"input_tokens": 1, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0, "output_tokens": 1},
			"total":     map[string]any{"input_tokens": 5, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0, "output_tokens": 2},
		}, nil)
	if _, err := DecryptSessionFile(t.Context(), AppQoder, noRootState, "", "", ring); !errors.Is(err, ErrProjectRootUnavailable) {
		t.Fatalf("missing root err = %v, want ErrProjectRootUnavailable", err)
	}

	// 6. Malformed JSON fails with ErrMalformedState; multiple usage segments fail with ErrAmbiguousUsage.
	badJSON := filepath.Join(projects, "proj-b", "s-bad", "state.json")
	if err := os.MkdirAll(filepath.Dir(badJSON), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badJSON, []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := DecryptSessionFile(t.Context(), AppQoder, badJSON, "", "", ring); !errors.Is(err, ErrMalformedState) {
		t.Fatalf("malformed json err = %v, want ErrMalformedState", err)
	}
	extraSeg := sealSegment(t, key, "s-amb", `D:\work\a`, "s1", map[string]any{
		"latest": map[string]any{"input_tokens": 1}, "total": map[string]any{"input_tokens": 1},
	})
	ambState := writeEncryptedState(t, projects, "proj-a", "s-amb", key, `D:\work\a`, []string{`D:\work\a`}, nil, "s0",
		map[string]any{
			"latest": map[string]any{"input_tokens": 1}, "total": map[string]any{"input_tokens": 1},
		}, map[string]json.RawMessage{"s1": extraSeg})
	if _, err := DecryptSessionFile(t.Context(), AppQoder, ambState, "", "", ring); !errors.Is(err, ErrAmbiguousUsage) {
		t.Fatalf("ambiguous usage err = %v, want ErrAmbiguousUsage", err)
	}
}
