package model

import (
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"io"
	"strconv"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

const observationSeparator = "\x1f"

// ContentFingerprintSeed holds the path-independent parts of a native content
// fingerprint. The source key still includes the original path and line.
type ContentFingerprintSeed struct {
	prefix  uint64
	buckets [32]byte
}

// PrepareContentFingerprint lets one usage observation be checked against
// multiple historical source paths without formatting its timestamp again.
func (e UsageEvent) PrepareContentFingerprint() ContentFingerprintSeed {
	return e.contentFingerprintSeed(e.HasFingerprintSeparator())
}

// HasFingerprintSeparator reports whether the legacy field boundaries are ambiguous.
func (e UsageEvent) HasFingerprintSeparator() bool {
	return strings.Contains(e.Model, observationSeparator) || strings.Contains(e.SessionID, observationSeparator) ||
		strings.Contains(e.RecordID, observationSeparator)
}

func (e UsageEvent) contentFingerprintSeed(framed bool) ContentFingerprintSeed {
	s := ContentFingerprintSeed{prefix: 14695981039346656037} // 64-bit FNV offset basis
	// Keep the established wire for ordinary observations. A legacy timestamp
	// cannot begin with the version marker. The path precedes a fixed-size tail.
	if framed {
		s.prefix = nativeContentHashText(s.prefix, "v2:")
	}
	for _, text := range [...]string{timeutil.FormatTimestampUTC(e.TS), e.Model, e.SessionID, e.RecordID} {
		if framed {
			s.prefix = nativeContentHashText(s.prefix, strconv.Itoa(len(text))+":")
		}
		s.prefix = nativeContentHashText(s.prefix, text)
		s.prefix = nativeContentHashText(s.prefix, observationSeparator)
	}
	for i, value := range [...]uint64{e.InputTokens, e.OutputTokens, e.CacheWriteTokens, e.CacheReadTokens} {
		binary.LittleEndian.PutUint64(s.buckets[8*i:8*i+8], value)
	}
	return s
}

const nativeContentHashPrime = 1099511628211 // 64-bit FNV-1a prime

func nativeContentHashText(h uint64, s string) uint64 {
	for i := 0; i < len(s); i++ {
		h = (h ^ uint64(s[i])) * nativeContentHashPrime
	}
	return h
}

// ForPath returns the raw 64-bit FNV-1a digest as encoded in the native key.
func (s ContentFingerprintSeed) ForPath(path string) uint64 {
	h := nativeContentHashText(s.prefix, path)
	for _, b := range s.buckets {
		h = (h ^ uint64(b)) * nativeContentHashPrime
	}
	return h
}

// ContentFingerprint excludes split buckets and project context as in v0.11.0.
func (e UsageEvent) ContentFingerprint() string {
	return fmt.Sprintf("%016x", e.PrepareContentFingerprint().ForPath(e.SourcePath))
}

// NativeSourceKey identifies an observation inside its source. ZCode updates
// a ledger row in place, so the file and ID alone identify its source owner.
func (e UsageEvent) NativeSourceKey() string {
	if e.Agent == MiMo {
		return "native|mimo|" + IdentityPair(e.MiMoSource, IdentityPair(e.SessionID, e.RecordID))
	}
	if e.Agent == ZCode {
		return "native|zcode|" + strconv.Itoa(len(e.SourcePath)) + ":" + e.SourcePath + e.RecordID
	}
	if e.Agent == Qoder || e.Agent == QoderCN || e.Agent == OpenCode {
		return "native|" + e.Agent.String() + "|" + IdentityPair(e.SourcePath, IdentityPair(e.SessionID, e.RecordID))
	}
	key := e.nativeSourceKey(e.PrepareContentFingerprint())
	if e.Agent == DeepSeekHarness {
		kind := "msg"
		if e.DSHAttempt {
			kind = "att"
		} else if strings.HasPrefix(e.RecordID, `["compact",`) {
			kind = "cmp"
		}
		const prefix = "native|deepseek-harness|"
		return prefix + kind + "|" + strings.TrimPrefix(key, prefix)
	}
	return key
}

// LegacyNativeSourceKey reproduces a pre-framing origin for verification
// against its stored payload. Never use it to look up an incoming request.
func (e UsageEvent) LegacyNativeSourceKey() string {
	return e.nativeSourceKey(e.contentFingerprintSeed(false))
}

func (e UsageEvent) nativeSourceKey(seed ContentFingerprintSeed) string {
	return "native|" + e.Agent.String() + "|" + e.SourcePath + "|" + strconv.FormatUint(e.Line, 10) + "|" + fmt.Sprintf("%016x", seed.ForPath(e.SourcePath))
}

// ObservationDigest is scoped to the observed facts, independent of the
// session, project or file that contains a Claude copy.
func (e UsageEvent) ObservationDigest() string {
	h := fnv.New64a()
	_, _ = io.WriteString(h, timeutil.FormatTimestampUTC(e.TS))
	_, _ = io.WriteString(h, observationSeparator)
	_, _ = io.WriteString(h, e.Model)
	var number [8]byte
	for _, tokens := range [...]uint64{e.InputTokens, e.OutputTokens, e.CacheWriteTokens, e.CacheReadTokens, e.CacheWrite5m, e.CacheWrite1h} {
		_, _ = io.WriteString(h, observationSeparator)
		binary.LittleEndian.PutUint64(number[:], tokens)
		_, _ = h.Write(number[:])
	}
	marker := "unknown"
	if e.CacheWriteSplitKnown {
		marker = "known"
	}
	_, _ = io.WriteString(h, observationSeparator+marker)
	return fmt.Sprintf("%016x", h.Sum64())
}

func (e UsageEvent) CopyIdentity() (scheme, value string, ok bool) {
	c := e.ClaudeCopy
	if e.Agent != ClaudeCode || c == nil || e.RecordID == "" || c.RequestID == "" || c.UUID == "" {
		return "", "", false
	}
	// The existing alias wire separates three raw identifiers with pipes.
	// Reject ambiguous copy evidence without changing any normal key or
	// discarding the event's within-session identity.
	if strings.ContainsRune(e.RecordID, '|') || strings.ContainsRune(c.RequestID, '|') || strings.ContainsRune(c.UUID, '|') {
		return "", "", false
	}
	return "claude-copy", e.RecordID + "|" + c.RequestID + "|" + c.UUID + "|" + e.ObservationDigest(), true
}
