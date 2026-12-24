package source

import (
	"bufio"
	"errors"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
)

// CollectStats is the observation count for a parsed file or collection.
// The collection layer recomputes FilesScanned and Events instead of adding
// those fields from file results. Global deduplication sets DuplicatesDropped.
type CollectStats struct {
	FilesScanned            uint64 `json:"files_scanned"`
	LinesSeen               uint64 `json:"lines_seen"`
	BadLines                uint64 `json:"bad_lines"`
	DuplicatesDropped       uint64 `json:"duplicates_dropped"`
	SkippedSidechain        uint64 `json:"skipped_sidechain"`
	SkippedSynthetic        uint64 `json:"skipped_synthetic"`
	SkippedZeroUsage        uint64 `json:"skipped_zero_usage,omitempty"`
	SkippedNoModel          uint64 `json:"skipped_no_model,omitempty"`
	IgnoredTokenUsageRecord uint64 `json:"ignored_token_usage_record,omitempty"`
	IOErrors                uint64 `json:"io_errors,omitempty"`
	Events                  uint64 `json:"events"`
}

// MergeFrom accumulates all the statistics of a peer collection.
func (s *CollectStats) MergeFrom(other CollectStats) {
	s.FilesScanned += other.FilesScanned
	s.DuplicatesDropped += other.DuplicatesDropped
	s.Events += other.Events
	s.AddFile(FileParse{Stats: other})
}

// AddFile accumulates the counters measured while parsing a single file.
func (s *CollectStats) AddFile(parsed FileParse) {
	other := parsed.Stats
	s.LinesSeen += other.LinesSeen
	s.BadLines += other.BadLines
	s.SkippedSidechain += other.SkippedSidechain
	s.SkippedSynthetic += other.SkippedSynthetic
	s.SkippedZeroUsage += other.SkippedZeroUsage
	s.SkippedNoModel += other.SkippedNoModel
	s.IgnoredTokenUsageRecord += other.IgnoredTokenUsageRecord
	s.IOErrors += other.IOErrors
}

// CodexQuotaPair is the suppressed count and the response it actually
// followed, independent of the pre-v7 parser's mirror position.
type CodexQuotaPair struct {
	Record, Count model.UsageEvent
}

// FileParse is the undeduplicated parsing result and cache unit for a file.
type FileParse struct {
	// DSHZeros carries the same identity, event time and rank as a positive
	// observation. A damaged terminal sample prevents caching this file.
	DSHZeros             []model.UsageEvent
	DSHDamaged           bool
	CodexQuotaPairs      []CodexQuotaPair
	AntigravityIDEGroups []model.AntigravityIDEGroup
	Stats                CollectStats
	Events               []model.UsageEvent
	ContentSHA256        *string
	Retractions          []string
	// PendingTail permits committing complete events but not caching this parse.
	PendingTail bool
}

// ForEachLine reads Rust str::lines-compatible physical lines in order. It
// includes blank lines in zero-based numbering without inventing an extra
// line after a final LF. There is no Scanner-sized line limit.
//
// A non-EOF read error discards an incomplete line and is returned. Adapters
// must discard the whole partial parse on an I/O failure, matching the
// baseline's read-before-parse behavior.
func ForEachLine(input io.Reader, visit func(line string, lineNo uint64) error) error {
	reader := bufio.NewReader(input)
	for lineNo := uint64(0); ; lineNo++ {
		line, err := reader.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if len(line) != 0 {
			if line[len(line)-1] == '\n' {
				line = line[:len(line)-1]
				if len(line) != 0 && line[len(line)-1] == '\r' {
					line = line[:len(line)-1]
				}
			}
			if err := visit(rustLossyUTF8(line), lineNo); err != nil {
				return err
			}
		}
		if err != nil {
			return nil
		}
	}
}

// rustLossyUTF8 substitutes U+FFFD for each maximal invalid subsequence as
// Rust's String::from_utf8_lossy does. A valid prefix followed by a malformed
// byte is one replacement, but separate illegal leading bytes each get one.
func rustLossyUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	var result strings.Builder
	result.Grow(len(s))
	start := 0
	for i := 0; i < len(s); {
		r, width := utf8.DecodeRuneInString(s[i:])
		if r != utf8.RuneError || width != 1 {
			i += width
			continue
		}
		result.WriteString(s[start:i])
		result.WriteRune(utf8.RuneError)
		i += invalidUTF8Prefix(s[i:])
		start = i
	}
	result.WriteString(s[start:])
	return result.String()
}

func invalidUTF8Prefix(s string) int {
	first := s[0]
	low, high := byte(0x80), byte(0xbf)
	width := 1
	switch {
	case first >= 0xc2 && first <= 0xdf:
		width = 2
	case first >= 0xe0 && first <= 0xef:
		width = 3
		if first == 0xe0 {
			low = 0xa0
		} else if first == 0xed {
			high = 0x9f
		}
	case first >= 0xf0 && first <= 0xf4:
		width = 4
		if first == 0xf0 {
			low = 0x90
		} else if first == 0xf4 {
			high = 0x8f
		}
	}
	i := 1
	for i < width && i < len(s) && s[i] >= low && s[i] <= high {
		i++
		low, high = 0x80, 0xbf
	}
	return i
}

// OpenInput opens a production source read-only or a physically validated file
// in the isolated acceptance tree. The caller closes the returned reader.
func OpenInput(path, acceptanceRoot string) (io.ReadCloser, error) {
	if acceptanceRoot != "" {
		f, err := discovery.OpenAcceptanceInput(path, acceptanceRoot)
		if err != nil {
			return nil, err
		}
		return f, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	return f, nil
}
