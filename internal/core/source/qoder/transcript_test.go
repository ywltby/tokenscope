package qoder

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
)

func TestTranscriptAnchorAndStreaming(t *testing.T) {
	const lines = `{"sessionId":"session","type":"assistant","message":{"id":"a","model":"auto"}}
{"sessionId":"session","type":"assistant","requestTokenAnchor":{"requestId":"req1"},"message":{"id":"a","model":"Auto"}}
{"sessionId":"session","type":"assistant","requestTokenAnchor":{"requestId":"req1"},"message":{"id":"b","model":"auto"}}
{"sessionId":"session","type":"assistant","requestId":"req2","message":{"model":"auto"}}
{"sessionId":"session","type":"assistant","message":{"id":"c","model":"claude-sonnet-4-5","usage":{"request_id":"req3"}}}
{"sessionId":"session","type":"assistant","message":{"model":"other"}}
{"sessionId":"session","type":"assistant","message":{"model":"<synthetic>","id":"e"}}
{"sessionId":"session","type":"user","message":{"model":"other","id":"f"}}
{"sessionId":"session","type":"assistant","message":`
	for _, tc := range []struct {
		last  string
		count int64
		label string
	}{
		{"req1", 1, "Auto"}, {"req2", 2, "Auto"}, {"", 3, model.MixedModels}, {"req3", 3, model.MixedModels},
	} {
		got, err := ReadTranscript(t.Context(), strings.NewReader(lines), "session", tc.last)
		if err != nil || got.Requests != tc.count || got.Model != tc.label {
			t.Errorf("last %s: %+v err=%v", tc.last, got, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := ReadTranscript(ctx, strings.NewReader(lines), "session", ""); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestSessionSelectionEvidence(t *testing.T) {
	// A single visible Auto selection can route to several internal codes.
	for _, tc := range []struct{ credits, want string }{
		{`{"byModel":{"qmodel_latest":{},"hmodel":{}}}`, "Auto"},
		{`{"byModel":{"vendor/model-a":{},"vendor/model-b":{}}}`, model.MixedModels},
	} {
		if got, missing := sessionModel(json.RawMessage(tc.credits), "Auto"); got != tc.want || !missing {
			t.Errorf("route evidence %s: %s, %v", tc.credits, got, missing)
		}
	}
	const concrete = "channel/vendor-v1"
	for _, tc := range []struct {
		ledger, observed, want string
		unpriced               bool
	}{
		{"auto", "", "Auto", true}, {"fast", "", "Fast", true}, {"unknown", "", model.UnknownModel, true},
		{"dfmodel", "Auto", "Auto", true}, {"qfmodel", concrete, concrete, false},
		{concrete, "Auto", concrete, false}, {concrete, "other-v2", model.MixedModels, true},
		{concrete, model.MixedModels, model.MixedModels, true},
		{"qmodel_latest", "", "qmodel_latest", true}, {"dmodel", "", "dmodel", true},
		{"qmodel_38max", "", "qmodel_38max", true}, {"gmodel_latest", "", "gmodel_latest", true},
		{"qfmodel", model.MixedModels, model.MixedModels, true},
	} {
		credits, _ := json.Marshal(map[string]any{"byModel": map[string]any{tc.ledger: 1}})
		got, unpriced := sessionModel(credits, tc.observed)
		if got != tc.want || unpriced != tc.unpriced {
			t.Errorf("%+v: got %q (unpriced %v)", tc, got, unpriced)
		}
	}
}
