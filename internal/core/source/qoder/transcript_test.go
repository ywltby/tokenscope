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
{"sessionId":"session","type":"assistant","requestTokenAnchor":{"requestId":"req1"},"message":{"id":"a","model":"auto"}}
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
		{"req1", 1, "auto"}, {"req2", 2, "auto"}, {"", 3, "claude-sonnet-4-5"}, {"req3", 3, "claude-sonnet-4-5"},
	} {
		got, err := ReadTranscript(t.Context(), strings.NewReader(lines), "session", tc.last)
		if err != nil || int64(len(got.Rows)) != tc.count || got.Rows[len(got.Rows)-1].Model != tc.label {
			t.Errorf("last %s: %+v err=%v", tc.last, got, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := ReadTranscript(ctx, strings.NewReader(lines), "session", ""); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestTranscriptTimeIsEarliestValidResponse(t *testing.T) {
	const lines = `{"sessionId":"s","type":"assistant","timestamp":"2026-12-11T17:00:01.123+08:00","message":{"id":"a","model":"auto"}}
{"sessionId":"s","type":"assistant","timestamp":"2026-12-11T09:00:00Z","message":{"id":"a","model":"auto"},"requestId":"r1"}
{"sessionId":"s","type":"assistant","timestamp":"2026-12-11T09:00:03Z","message":{"id":"b","model":"auto"},"requestId":"r1"}
{"sessionId":"s","type":"assistant","timestamp":"invalid","message":{"id":"c","model":"dfmodel"}}`
	got, err := ReadTranscript(t.Context(), strings.NewReader(lines), "s", "")
	if err != nil || len(got.Rows) != 2 {
		t.Fatal(got, err)
	}
	detail := got.usage(model.TokenCounts{Input: 100}, TokenUsage{})
	if detail.Rows[0].TS.Format("2006-01-02T15:04:05Z07:00") != "2026-12-11T09:00:00Z" || !detail.Rows[1].TS.IsZero() {
		t.Fatal(detail.Rows)
	}
}

func TestSessionSelectionEvidence(t *testing.T) {
	for _, raw := range []string{"auto", "Auto", "dfmodel", "QfModel", "org/Model-V1.2", "GFModel", "qmodel_latest_preview"} {
		usage, _ := model.NewSessionUsage([]model.SessionRequest{{Model: raw}}, model.TokenCounts{Input: 1})
		got, missing := sessionModel(json.RawMessage(`{"byModel":{"backend-other":{}}}`), usage)
		if got != raw || missing != (raw != "org/Model-V1.2") {
			t.Errorf("got %q (unpriced %v) for %q", got, missing, raw)
		}
	}
}

func TestTranscriptLatestAndMalformedUsage(t *testing.T) {
	const raw = `{"sessionId":"s","type":"assistant","message":{"id":"a","model":"dfmodel","usage":{"request_id":"r1","input_tokens":-1}}}
{"sessionId":"s","type":"assistant","message":{"id":"b","model":"auto","usage":{"request_id":"r2","input_tokens":0}}}
{"sessionId":"s","type":"assistant","message":{"id":"c","model":"other"}}`
	data, err := ReadTranscript(t.Context(), strings.NewReader(raw), "s", "r2")
	if err != nil || len(data.Rows) != 2 || data.Rows[0].Model != "dfmodel" {
		t.Fatalf("bad optional counters hid request or changed cutoff: %+v %v", data, err)
	}
	total := model.TokenCounts{Input: 60, CacheRead: 40, CacheWrite: 5, Output: 10}
	usage := data.usage(total, TokenUsage{InputTokens: 40, CacheReadInputTokens: 10, OutputTokens: 6})
	if usage.Rows[0].Known || !usage.Rows[1].Known || usage.Rows[1].Model != "auto" ||
		usage.Rows[1].Counts().Total().String() != "46" || usage.Remainder.Total().String() != "69" {
		t.Fatal(usage)
	}
	if got := data.usage(total, TokenUsage{InputTokens: 110}); got.Rows[1].Known || got.Remainder != total {
		t.Fatal(got)
	}
}

func TestTranscriptInputRequiresLedgerAgreement(t *testing.T) {
	const log = `{"type":"runtime-config","contextWindow":1000000}
{"sessionId":"s","type":"assistant","message":{"id":"a","model":"qfmodel","usage":{"context_usage_ratio":0.123456}}}
{"sessionId":"s","type":"assistant","message":{"id":"b","model":"qfmodel","usage":{"context_usage_ratio":0.001}}}`
	data, err := ReadTranscript(t.Context(), strings.NewReader(log), "s", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range []uint64{124456, 124457} {
		usage := data.usage(model.TokenCounts{Input: input - 100, CacheRead: 100, Output: 60}, TokenUsage{})
		if (input == 124456) != (usage.Rows[0].Prompt == 123456 && usage.Rows[1].Prompt == 1000) || usage.Rows[0].Known {
			t.Fatal(usage.Rows)
		}
	}
}
