package antigravityide

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/testutil"
	"google.golang.org/protobuf/encoding/protowire"
)

const (
	synthCascade        = "fixture-session"
	synthTrajectory     = "fixture-trajectory"
	synthWorkspace      = "file:///D:/One"
	synthBase           = int64(1767225600)
	testConversationKey = "TokenScope:IDE:test-only:v1:0000"
)

func directContext(ctx context.Context) context.Context {
	return WithConversationKey(ctx, []byte(testConversationKey))
}

func synthVarint(b []byte, num protowire.Number, v uint64) []byte {
	b = protowire.AppendTag(b, num, protowire.VarintType)
	return protowire.AppendVarint(b, v)
}
func synthBytes(b []byte, num protowire.Number, v []byte) []byte {
	b = protowire.AppendTag(b, num, protowire.BytesType)
	return protowire.AppendBytes(b, v)
}
func synthString(b []byte, num protowire.Number, v string) []byte {
	return synthBytes(b, num, []byte(v))
}
func synthTimestamp(sec int64, nanos uint32) []byte {
	var b []byte
	if sec != 0 {
		b = synthVarint(b, 1, uint64(sec))
	}
	if nanos != 0 {
		b = synthVarint(b, 2, uint64(nanos))
	}
	return b
}
func synthUsage(model uint64, input, output, read, write, thinking, response uint64, id string) []byte {
	var b []byte
	for _, f := range []struct {
		num   protowire.Number
		value uint64
	}{{1, model}, {2, input}, {3, output}, {4, write}, {5, read}, {9, thinking}, {10, response}} {
		if f.value != 0 {
			b = synthVarint(b, f.num, f.value)
		}
	}
	if id != "" {
		b = synthString(b, 11, id)
	}
	return b
}
func synthRetry(usage []byte, errorText string) []byte {
	var b []byte
	if usage != nil {
		b = synthBytes(b, 2, usage)
	}
	if errorText != "" {
		b = synthString(b, 3, errorText)
	}
	return b
}
func synthSource(cascade, trajectory string, step, generator uint64) []byte {
	var b []byte
	b = synthString(b, 1, trajectory)
	b = synthVarint(b, 2, step)
	b = synthVarint(b, 3, generator)
	b = synthString(b, 4, cascade)
	return b
}
func synthStepMeta(created, usage, source []byte, retries ...[]byte) []byte {
	var b []byte
	b = synthBytes(b, 1, created)
	if usage != nil {
		b = synthBytes(b, 9, usage)
	}
	if source != nil {
		b = synthBytes(b, 20, source)
	}
	for _, retry := range retries {
		b = synthBytes(b, 28, retry)
	}
	return b
}
func synthStep(kind, status uint64, meta []byte) []byte {
	var b []byte
	b = synthVarint(b, 1, kind)
	b = synthVarint(b, 4, status)
	return synthBytes(b, 5, meta)
}
func synthChat(model uint64, usage, created []byte, retries ...[]byte) []byte {
	var b []byte
	if model != 0 {
		b = synthVarint(b, 3, model)
	}
	if usage != nil {
		b = synthBytes(b, 4, usage)
	}
	b = synthBytes(b, 9, synthBytes(nil, 4, created))
	for _, retry := range retries {
		b = synthBytes(b, 17, retry)
	}
	return b
}
func synthGenerator(chat []byte, indices []uint64, packed bool, errorText string) []byte {
	var b []byte
	if chat != nil {
		b = synthBytes(b, 1, chat)
	}
	if packed && len(indices) > 0 {
		var packedIndices []byte
		for _, v := range indices {
			packedIndices = protowire.AppendVarint(packedIndices, v)
		}
		b = synthBytes(b, 2, packedIndices)
	} else {
		for _, v := range indices {
			b = synthVarint(b, 2, v)
		}
	}
	if errorText != "" {
		b = synthString(b, 5, errorText)
	}
	return b
}
func synthWorkspaceMessage(uri string) []byte { return synthString(nil, 1, uri) }
func synthTrajectoryMessage(cascade, trajectory string, steps, generators [][]byte, workspaces ...string) []byte {
	var b []byte
	b = synthString(b, 1, trajectory)
	for _, s := range steps {
		b = synthBytes(b, 2, s)
	}
	for _, g := range generators {
		b = synthBytes(b, 3, g)
	}
	b = synthString(b, 6, cascade)
	if len(workspaces) > 0 {
		var metadata []byte
		for _, ws := range workspaces {
			metadata = synthBytes(metadata, 1, synthWorkspaceMessage(ws))
		}
		b = synthBytes(b, 7, metadata)
	}
	return b
}
func synthEncrypt(t *testing.T, plain []byte) []byte {
	t.Helper()
	return synthEncryptWithKey(t, []byte(testConversationKey), plain)
}

func synthEncryptWithKey(t *testing.T, key, plain []byte) []byte {
	t.Helper()
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, gcm.NonceSize())
	for i := range nonce {
		nonce[i] = byte(i + 1)
	}
	return append(nonce, gcm.Seal(nil, nonce, plain, nil)...)
}
func synthConversation(t *testing.T, cascade, prefix string) []byte {
	t.Helper()
	mainUsage := synthUsage(0, 10, 5, 100, 2, 2, 3, prefix+"A")
	retryA := synthRetry(synthUsage(0, 4, 3, 60, 0, 1, 2, prefix+"A"), "synthetic-error")
	retryB := synthRetry(synthUsage(0, 6, 2, 40, 2, 1, 1, prefix+"B"), "")
	gen0 := synthGenerator(
		synthChat(0, mainUsage, synthTimestamp(synthBase, 123456789), retryA, retryB),
		[]uint64{0, 1}, true, "")
	gen1 := synthGenerator(
		synthChat(330, synthUsage(330, 7, 3, 0, 0, 0, 0, prefix+"D"), synthTimestamp(synthBase+3, 0)),
		[]uint64{2}, false, "synthetic-error")
	gen2 := synthGenerator(
		synthChat(1000, synthUsage(1000, 1, 1, 0, 0, 0, 0, prefix+"E"), synthTimestamp(synthBase+6, 0)),
		nil, false, "")
	steps := [][]byte{
		synthStep(14, 3, synthStepMeta(synthTimestamp(synthBase+1, 0), nil,
			synthSource(cascade, synthTrajectory, 0, 0))),
		synthStep(15, 3, synthStepMeta(synthTimestamp(synthBase+2, 0), nil,
			synthSource(cascade, synthTrajectory, 1, 0))),
		synthStep(17, 3, synthStepMeta(synthTimestamp(synthBase+3, 0), nil,
			synthSource(cascade, synthTrajectory, 2, 1))),
		synthStep(23, 3, synthStepMeta(synthTimestamp(synthBase+4, 0),
			synthUsage(312, 2, 1, 5, 0, 0, 0, prefix+"C"), nil)),
		synthStep(85, 7, synthStepMeta(synthTimestamp(synthBase+5, 0),
			synthUsage(0, 0, 5, 0, 0, 0, 0, prefix+"browser"), nil)),
		synthStep(14, 3, synthStepMeta(synthTimestamp(synthBase+6, 0), nil,
			synthSource(cascade, synthTrajectory, 5, 0))),
	}
	return synthEncrypt(t, synthTrajectoryMessage(cascade, synthTrajectory, steps, [][]byte{gen0, gen1, gen2}, synthWorkspace))
}

func TestDirectPages(t *testing.T) {
	raw := synthConversation(t, synthCascade, "")
	p, err := DirectPages(directContext(t.Context()), synthCascade, raw)
	if err != nil {
		t.Fatal(err)
	}
	head, err := p.Head(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	wantHead := Header{Version: Version, CascadeID: synthCascade, TrajectoryID: synthTrajectory,
		Steps: 6, Generators: 3, Project: "D:/One"}
	if head != wantHead {
		t.Fatalf("header %+v", head)
	}
	rows, err := Read(t.Context(), synthCascade, p)
	if err != nil {
		t.Fatal(err)
	}
	order := []string{"A", "B", "D", "E", "C", "browser"}
	if len(rows) != len(order) {
		t.Fatalf("responses %d", len(rows))
	}
	created := func(sec int64, nanos int64) time.Time { return time.Unix(sec, nanos).UTC() }
	want := map[string]struct {
		model                              string
		counts                             model.TokenCounts
		created                            time.Time
		kind                               string
		index                              int
		detailed, groupFailed, attemptFail bool
	}{
		"A": {"", model.TokenCounts{Input: 4, Output: 3, CacheRead: 60}, created(synthBase, 123456789),
			"MAIN", 0, true, false, true},
		"B": {"", model.TokenCounts{Input: 6, Output: 2, CacheRead: 40, CacheWrite: 2}, created(synthBase, 123456789),
			"MAIN", 0, true, false, false},
		"D": {"gemini-2.5-flash-lite", model.TokenCounts{Input: 7, Output: 3}, created(synthBase+3, 0),
			"MAIN", 1, false, true, false},
		"E": {"", model.TokenCounts{Input: 1, Output: 1}, created(synthBase+6, 0),
			"MAIN", 2, false, false, false},
		"C": {"gemini-2.5-flash", model.TokenCounts{Input: 2, Output: 1, CacheRead: 5}, created(synthBase+4, 0),
			"CHECKPOINT", 3, false, false, false},
		"browser": {"", model.TokenCounts{Output: 5}, created(synthBase+5, 0),
			"BROWSER_SUBAGENT", 4, false, true, false},
	}
	var total model.TokenCounts
	for i, r := range rows {
		if r.ID != order[i] {
			t.Fatalf("order %d: %q", i, r.ID)
		}
		w, ok := want[r.ID]
		if !ok {
			t.Fatalf("unexpected response %q", r.ID)
		}
		if r.Model != w.model || r.Counts != w.counts || !r.CreatedAt.Equal(w.created) ||
			r.Group.Kind != w.kind || r.Group.Index != w.index || r.Detailed != w.detailed ||
			r.GroupFailed != w.groupFailed || r.AttemptFailed != w.attemptFail {
			t.Fatalf("response %s: %+v", r.ID, r)
		}
		total, err = total.CheckedAdd(r.Counts)
		if err != nil {
			t.Fatal(err)
		}
	}
	if total.Input != 20 || total.Output != 15 || total.CacheRead != 105 || total.CacheWrite != 2 || total.PromptTokens() != 127 {
		t.Fatalf("totals %+v", total)
	}
	// The step with a source and no generator index is legal context, not output.
	if len(rows) != 6 {
		t.Fatal("context step counted as a response")
	}
}

func TestDirectPlaceholderModelsRequireResponseProvider(t *testing.T) {
	stamp := synthTimestamp(synthBase, 0)
	usage := func(id string, m, provider uint64) []byte {
		return synthVarint(synthUsage(m, 1, 0, 0, 0, 0, 0, id), 6, provider)
	}
	main := func(u []byte, attempts ...[]byte) []byte {
		return synthGenerator(synthChat(1008, u, stamp, attempts...), nil, false, "")
	}
	generators := [][]byte{
		main(usage("pro", 1008, 24)),
		main(synthUsage(0, 2, 0, 0, 0, 0, 0, ""),
			synthRetry(usage("opus45", 1012, 26), "failed"),
			synthRetry(usage("opus46", 1026, 26), "")),
		main(usage("wrong", 1008, 26)),
		main(usage("summary", 1026, 26), synthRetry(usage("wrong-retry", 1026, 24), "")),
		main(synthUsage(1012, 1, 0, 0, 0, 0, 0, "missing")),
		main(usage("unverified", 1019, 24)),
	}
	browser := append(synthVarint(nil, 6, 24), synthUsage(1018, 1, 0, 0, 0, 0, 0, "flash")...)
	steps := [][]byte{synthStep(85, 3, synthStepMeta(stamp, browser, nil))}
	raw := synthEncrypt(t, synthTrajectoryMessage(synthCascade, synthTrajectory, steps, generators))
	_, rows, _, err := ParseConversation(directContext(t.Context()), synthCascade, raw)
	want := map[string]string{
		"pro": "gemini-3-pro-high", "flash": "gemini-3-flash",
		"opus45": "claude-opus-4-5-thinking", "opus46": "claude-opus-4-6-thinking",
		"wrong": "", "wrong-retry": "", "missing": "", "unverified": "",
	}
	if err != nil || len(rows) != len(want) {
		t.Fatalf("responses=%d err=%v", len(rows), err)
	}
	for _, row := range rows {
		if name, ok := want[row.ID]; !ok || row.Model != name || row.Counts.Input != 1 {
			t.Errorf("response %s: model=%q want=%q counts=%+v", row.ID, row.Model, name, row.Counts)
		}
	}
}

func TestDirectPagesRejectsUnverifiedInput(t *testing.T) {
	raw := synthConversation(t, synthCascade, "")
	plain := synthTrajectoryMessage(synthCascade, synthTrajectory, nil, nil, synthWorkspace)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	tampered := append([]byte(nil), raw...)
	tampered[len(tampered)-1] ^= 1
	cases := map[string]struct {
		raw     []byte
		cascade string
		ctx     context.Context
	}{
		"tampered":  {tampered, synthCascade, t.Context()},
		"truncated": {raw[:11], synthCascade, t.Context()},
		"plaintext": {plain, synthCascade, t.Context()},
		"bad wire":  {synthEncrypt(t, []byte{0xff}), synthCascade, t.Context()},
		"wrong id":  {raw, "other-session", t.Context()},
		"cancelled": {raw, synthCascade, ctx},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			p, err := DirectPages(directContext(tc.ctx), tc.cascade, tc.raw)
			if err == nil || p != nil {
				t.Fatalf("accepted %v", p)
			}
			if name == "cancelled" && !errors.Is(err, context.Canceled) {
				t.Fatalf("cancelled context returned %v", err)
			}
		})
	}
}

func TestDirectPagesLimits(t *testing.T) {
	var steps [][]byte
	for i := 0; i <= maxRows; i++ {
		steps = append(steps, synthStep(0, 0, nil))
	}
	raw := synthEncrypt(t, synthTrajectoryMessage(synthCascade, synthTrajectory, steps, nil, synthWorkspace))
	p, err := DirectPages(directContext(t.Context()), synthCascade, raw)
	if !errors.Is(err, errLimit) || p != nil {
		t.Fatalf("row limit: %v", err)
	}
}

func TestDirectPagesWorkspace(t *testing.T) {
	for _, tc := range []struct {
		name       string
		workspaces []string
		project    string
	}{
		{"one", []string{synthWorkspace}, "D:/One"},
		{"none", nil, ""},
		{"two", []string{synthWorkspace, "file:///D:/Two"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := synthEncrypt(t, synthTrajectoryMessage(synthCascade, synthTrajectory, nil, nil, tc.workspaces...))
			p, err := DirectPages(directContext(t.Context()), synthCascade, raw)
			if err != nil {
				t.Fatal(err)
			}
			if h, err := p.Head(t.Context()); err != nil || h.Project != tc.project {
				t.Fatalf("header %+v, %v", h, err)
			}
			if rows, err := Read(t.Context(), synthCascade, p); err != nil || len(rows) != 0 {
				t.Fatalf("empty rows %v, %v", rows, err)
			}
		})
	}
}

func TestDirectPagesUnknownReference(t *testing.T) {
	source := synthSource(synthCascade, synthTrajectory, 0, 0)
	steps := [][]byte{synthStep(91, 3, synthStepMeta(synthTimestamp(synthBase, 0), nil, source))}
	generator := synthGenerator(synthChat(0, nil, synthTimestamp(synthBase, 0)), nil, true, "")
	raw := synthEncrypt(t, synthTrajectoryMessage(synthCascade, synthTrajectory, steps, [][]byte{generator}, synthWorkspace))
	p, err := DirectPages(directContext(t.Context()), synthCascade, raw)
	if err != nil {
		t.Fatal(err)
	}
	if rows, err := Read(t.Context(), synthCascade, p); err == nil || rows != nil {
		t.Fatalf("unknown source type accepted: %v", rows)
	}
}

func TestInspectDirect(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	dir := filepath.Join(root, "conversations")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("fixture-session.pb", synthConversation(t, "fixture-session", ""))
	write("second-session.pb", synthConversation(t, "second-session", "second-"))
	write("empty-session.pb", nil)
	write("bad name.pb", []byte("not a session"))
	inv, err := InspectDirect(directContext(t.Context()), dir)
	if err != nil {
		t.Fatal(err)
	}
	want := DirectInventory{
		Files: 3, Empty: 1, Skipped: 1, Sessions: 2, Steps: 12, Generators: 6,
		Groups: 10, Responses: 12, Main: 8, Checkpoint: 2, Browser: 2, FailedAttempts: 2,
		Tokens: "284", Input: "40", Output: "30", CacheRead: "210", CacheWrite: "4",
	}
	if inv != want {
		t.Fatalf("inventory %+v", inv)
	}
	badRoot := testutil.RecycledTempDir(t)
	bad := filepath.Join(badRoot, "conversations")
	if err := os.Mkdir(bad, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bad, "broken-session.pb"), []byte("not encrypted"), 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := InspectDirect(directContext(t.Context()), bad); err == nil || got != (DirectInventory{}) {
		t.Fatalf("bad input: %+v %v", got, err)
	}
	unsafe := filepath.Join(root, "elsewhere")
	if err := os.Mkdir(unsafe, 0700); err != nil {
		t.Fatal(err)
	}
	if got, err := InspectDirect(directContext(t.Context()), unsafe); err == nil || got != (DirectInventory{}) {
		t.Fatalf("unsafe dir: %+v %v", got, err)
	}
}

func TestSyntheticIDEFixture(t *testing.T) {
	const cascade = "fixture-direct"
	created := synthTimestamp(synthBase, 0)
	usage := synthUsage(312, 10, 5, 100, 2, 0, 0, "synthetic-response")
	gen := synthGenerator(synthChat(312, usage, created), []uint64{0}, true, "")
	step := synthStep(14, 3, synthStepMeta(created, nil, synthSource(cascade, synthTrajectory, 0, 0)))
	want := synthEncrypt(t, synthTrajectoryMessage(cascade, synthTrajectory, [][]byte{step}, [][]byte{gen}, synthWorkspace))
	got, err := os.ReadFile(filepath.Join(testutil.CheckoutRoot(t), "testdata/fixtures/antigravity-ide/direct.pb"))
	if err != nil || !bytes.Equal(want, got) {
		t.Fatal("synthetic IDE fixture does not match the golden input")
	}
}
