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

// ContentFingerprint preserves the bytes of the v0.11.0 history source key.
// Split buckets and project context were not part of that historical digest.
func (e UsageEvent) ContentFingerprint() string {
	h := fnv.New64a()
	for i, field := range [...]string{timeutil.FormatTimestampUTC(e.TS), e.Model, e.SessionID, e.RecordID, e.SourcePath} {
		if i != 0 {
			_, _ = io.WriteString(h, observationSeparator)
		}
		_, _ = io.WriteString(h, field)
	}
	var number [8]byte
	for _, tokens := range [...]uint64{e.InputTokens, e.OutputTokens, e.CacheWriteTokens, e.CacheReadTokens} {
		binary.LittleEndian.PutUint64(number[:], tokens)
		_, _ = h.Write(number[:])
	}
	return fmt.Sprintf("%016x", h.Sum64())
}

// NativeSourceKey identifies an observation inside its source. ZCode updates
// a ledger row in place, so the file and ID alone identify its source owner.
func (e UsageEvent) NativeSourceKey() string {
	if e.Agent == ZCode {
		return "native|zcode|" + strconv.Itoa(len(e.SourcePath)) + ":" + e.SourcePath + e.RecordID
	}
	return "native|" + e.Agent.String() + "|" + e.SourcePath + "|" + strconv.FormatUint(e.Line, 10) + "|" + e.ContentFingerprint()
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
