package model_test

import (
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

func TestNativeSourceAndCopyFingerprintsMatchV011(t *testing.T) {
	event := model.UsageEvent{
		TS: time.Date(2026, 11, 8, 23, 10, 20, 123, time.UTC), Agent: model.ClaudeCode,
		Model: "\u6a21\u578b/claude-sonnet-4.5", SessionID: "thread", RecordID: "m_1",
		Project: "not-hashed", SourcePath: "C:\\bench\\fixture.jsonl", Line: 37,
		ClaudeCopy:  &model.ClaudeCopyEvidence{RequestID: "req", UUID: "copy"},
		InputTokens: 310, OutputTokens: 220, CacheWriteTokens: 17, CacheReadTokens: 209,
		CacheWrite5m: 10, CacheWrite1h: 7, CacheWriteSplitKnown: true,
	}
	const digest = "cb6339ca83b997f6"
	const content = "ab7b27a35670ed75"
	if got := event.ContentFingerprint(); got != content {
		t.Errorf("content fingerprint %q, want pinned Rust %q", got, content)
	}
	if got := event.NativeSourceKey(); got != "native|claude-code|C:\\bench\\fixture.jsonl|37|"+content {
		t.Errorf("native source key %q", got)
	}
	if got := event.ObservationDigest(); got != digest {
		t.Errorf("copy observation digest %q, want pinned Rust %q", got, digest)
	}
	if scheme, value, ok := event.CopyIdentity(); !ok || scheme != "claude-copy" || value != "m_1|req|copy|"+digest {
		t.Errorf("copy identity %q, %q, %t", scheme, value, ok)
	}
	copy := event
	copy.SessionID, copy.SourcePath, copy.Project = "fork", "C:\\fork.jsonl", "other-project"
	if copy.ObservationDigest() != digest || copy.ContentFingerprint() == content {
		t.Error("copy digest must exclude the context, source fingerprint must include source position")
	}
	copy = event
	copy.CacheWrite5m, copy.CacheWrite1h = 7, 10
	if copy.ContentFingerprint() != content || copy.ObservationDigest() == digest {
		t.Error("old source keys exclude subdivisions, copy evidence must include them")
	}
	copy = event
	copy.Agent = model.Codex
	if _, _, ok := copy.CopyIdentity(); ok {
		t.Fatal("non-Claude copy evidence was accepted")
	}
}

func TestClaudeCopyIdentityRejectsAmbiguousDelimiterInEveryEvidenceField(t *testing.T) {
	for _, tc := range []struct {
		name, record, request, uuid string
	}{
		{"message ID", "m|r", "q", "u"},
		{"request ID", "m", "r|q", "u"},
		{"message UUID", "m", "r", "q|u"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := model.UsageEvent{
				Agent: model.ClaudeCode, SessionID: "permitted-session", RecordID: tc.record,
				ClaudeCopy: &model.ClaudeCopyEvidence{RequestID: tc.request, UUID: tc.uuid},
			}
			if scheme, value, ok := e.CopyIdentity(); ok || scheme != "" || value != "" {
				t.Fatalf("ambiguous cross-session evidence got scheme=%q value=%q present=%t", scheme, value, ok)
			}
			want := "permitted-session|" + tc.record
			if tc.record == "m|r" {
				want = "v2:7065726d69747465642d73657373696f6e:6d7c72"
			}
			if scheme, value, ok := e.NativeIdentity(); !ok || scheme != "claude-message" || value != want {
				t.Fatalf("within-session identity must remain intact: scheme=%q value=%q present=%t", scheme, value, ok)
			}
		})
	}
}

func TestPreparedContentFingerprintMatchesOriginalWireBytes(t *testing.T) {
	e := model.UsageEvent{
		Agent: model.CodeBuddyCLI, TS: time.Unix(-12345, 9).In(time.FixedZone("test", 19800)),
		Model: "名称with|delimiters", SessionID: "test-session", RecordID: "[\"step\",\"消息\",1]",
		InputTokens: 0, OutputTokens: 256, CacheWriteTokens: 1 << 60, CacheReadTokens: ^uint64(0),
	}
	prepared := e.PrepareContentFingerprint()
	for _, path := range []string{"", "C:\\目录\\raw.jsonl", "C:/目录|copy/raw.jsonl", "invalid-byte-\xff"} {
		h := fnv.New64a()
		_, _ = h.Write([]byte(strings.Join([]string{timeutil.FormatTimestampUTC(e.TS), e.Model, e.SessionID, e.RecordID, path}, "\x1f")))
		for _, n := range []uint64{e.InputTokens, e.OutputTokens, e.CacheWriteTokens, e.CacheReadTokens} {
			_, _ = h.Write(binary.LittleEndian.AppendUint64(nil, n))
		}
		e.SourcePath = path
		want := h.Sum64()
		if got := prepared.ForPath(path); got != want {
			t.Errorf("raw digest for %q = %016x, want %016x", path, got, want)
		}
		if got, expected := e.ContentFingerprint(), fmt.Sprintf("%016x", want); got != expected {
			t.Errorf("native digest for %q = %s, want %s", path, got, expected)
		}
		if e.NativeSourceKey() != e.LegacyNativeSourceKey() {
			t.Fatalf("ordinary origin changed for %q", path)
		}
	}
}

func TestNativeSourceFingerprintFramesUnitSeparator(t *testing.T) {
	e := model.UsageEvent{Agent: model.CodeBuddyCLI, TS: time.Unix(-12345, 9),
		SourcePath: "C:/目录|copy/raw.jsonl", Line: 1, InputTokens: 256}
	var legacy string
	seen := make(map[string]bool)
	for _, fields := range [][3]string{
		{"名称\x1fwith|delimiters", "test-session", "消息"},
		{"名称", "with|delimiters\x1ftest-session", "消息"},
		{"名称", "with|delimiters", "test-session\x1f消息"},
	} {
		e.Model, e.SessionID, e.RecordID = fields[0], fields[1], fields[2]
		if legacy == "" {
			legacy = e.LegacyNativeSourceKey()
		}
		key := e.NativeSourceKey()
		if e.LegacyNativeSourceKey() != legacy || seen[key] || key == legacy || !strings.HasSuffix(key, "|"+e.ContentFingerprint()) {
			t.Fatalf("ambiguous source key for %q: %s", fields, key)
		}
		seen[key] = true
	}
}
