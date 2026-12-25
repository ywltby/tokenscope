package model_test

import (
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
)

func TestQoderAgentIdentityAndUnknownModel(t *testing.T) {
	for _, want := range []struct {
		id  string
		app model.AgentKind
	}{
		{"qoder", model.Qoder},
		{"qoder-cn", model.QoderCN},
	} {
		got, err := model.ParseAgentKind(want.id)
		if err != nil || got != want.app {
			t.Fatalf("ParseAgentKind(%q) = %q, %v", want.id, got, err)
		}
		if !got.IsUnknownModel("unknown") || !got.IsUnknownModel(" UNKNOWN ") || got.IsUnknownModel("claude-sonnet-4-5") {
			t.Fatalf("%s IsUnknownModel unexpected", got)
		}
	}

	q := model.UsageEvent{Agent: model.Qoder, SessionID: "s1", RecordID: "s0", SourcePath: "C:/a/state.json", InputTokens: 10}
	cn := model.UsageEvent{Agent: model.QoderCN, SessionID: "s1", RecordID: "s0", SourcePath: "C:/b/state.json", InputTokens: 10}
	schemeQ, valQ, okQ := q.NativeIdentity()
	schemeCN, valCN, okCN := cn.NativeIdentity()
	if !okQ || !okCN || schemeQ != "qoder-session" || schemeCN != "qoder-session" || valQ != valCN {
		t.Fatalf("unexpected Qoder identity: %q/%q/%t vs %q/%q/%t", schemeQ, valQ, okQ, schemeCN, valCN, okCN)
	}
	if q.NativeSourceKey() == cn.NativeSourceKey() {
		t.Fatalf("expected distinct native source keys for qoder vs qoder-cn: %q", q.NativeSourceKey())
	}
	later := q
	later.InputTokens = 999
	later.OutputTokens = 88
	if q.NativeSourceKey() != later.NativeSourceKey() {
		t.Fatalf("expected Qoder session ledger NativeSourceKey to remain stable on growth: %q != %q", q.NativeSourceKey(), later.NativeSourceKey())
	}
	invalid := q
	invalid.RecordID = "bad\x00id"
	if _, _, ok := invalid.NativeIdentity(); ok {
		t.Fatal("expected NUL record id to be rejected")
	}
}
