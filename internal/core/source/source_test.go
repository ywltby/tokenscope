package source_test

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestSharedCollectStatsRustWireAndFileAccumulation(t *testing.T) {
	zero, err := json.Marshal(source.CollectStats{})
	wantZero := `{"files_scanned":0,"lines_seen":0,"bad_lines":0,"duplicates_dropped":0,"skipped_sidechain":0,"skipped_synthetic":0,"events":0}`
	if err != nil || string(zero) != wantZero {
		t.Fatalf("zero CollectStats = %s, %v", zero, err)
	}
	fileStats := source.CollectStats{
		FilesScanned: 1, LinesSeen: 2, BadLines: 3, DuplicatesDropped: 4, SkippedSidechain: 5, SkippedSynthetic: 6,
		SkippedZeroUsage: 7, SkippedNoModel: 8, IgnoredTokenUsageRecord: 9, IOErrors: 10, Events: 11,
	}
	nonzero, err := json.Marshal(fileStats)
	wantNonzero := `{"files_scanned":1,"lines_seen":2,"bad_lines":3,"duplicates_dropped":4,"skipped_sidechain":5,"skipped_synthetic":6,"skipped_zero_usage":7,"skipped_no_model":8,"ignored_token_usage_record":9,"io_errors":10,"events":11}`
	if err != nil || string(nonzero) != wantNonzero {
		t.Fatalf("nonzero CollectStats = %s, %v", nonzero, err)
	}
	fingerprint := "synthetic-fingerprint"
	f := source.FileParse{
		Stats: fileStats, Events: []model.UsageEvent{{Agent: model.Codex}},
		ContentSHA256: &fingerprint, Retractions: []string{"synthetic-retraction"},
	}
	var got source.CollectStats
	got.AddFile(f)
	want := fileStats
	want.FilesScanned, want.DuplicatesDropped, want.Events = 0, 0, 0
	if got != want {
		t.Fatalf("AddFile got %+v, want %+v", got, want)
	}
	got.MergeFrom(fileStats)
	want = source.CollectStats{
		FilesScanned: 1, LinesSeen: 4, BadLines: 6, DuplicatesDropped: 4, SkippedSidechain: 10, SkippedSynthetic: 12,
		SkippedZeroUsage: 14, SkippedNoModel: 16, IgnoredTokenUsageRecord: 18, IOErrors: 20, Events: 11,
	}
	if got != want {
		t.Fatalf("MergeFrom got %+v, want %+v", got, want)
	}
}

func TestSharedForEachLineMatchesRustPhysicalLines(t *testing.T) {
	long := strings.Repeat("八", 112_000)
	cases := []struct {
		name, text string
		lines      []string
	}{
		{"empty", "", nil},
		{"one empty physical line", "\n", []string{""}},
		{"trailing newline has no phantom line", "a\n", []string{"a"}},
		{"blank counts as a physical line", "a\n\n", []string{"a", ""}},
		{"only CR before LF stripped", "a\r\nb\r\r\nc\r", []string{"a", "b\r", "c\r"}},
		{"physical line can exceed scanner limit", long + "\n\n" + "最后一行", []string{long, "", "最后一行"}},
		{"BOM and valid replacement are preserved", "\ufeff中�\n\x00", []string{"\ufeff中�", "\x00"}},
		{"malformed prefixes use Rust UTF-8 grouping", "\xff\xfe\xc0\xaf\n\xe2\x82Z\xf0\x9f\x92!\n\xed\xa0\x80\xf4\x90\x80\x80\n\xf1\x80", []string{"����", "�Z�!", "�������", "�"}},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			reader := strings.NewReader(tt.text)
			var got []string
			err := source.ForEachLine(reader, func(line string, lineNo uint64) error {
				if lineNo != uint64(len(got)) {
					t.Errorf("physical line number = %d, want %d", lineNo, len(got))
				}
				got = append(got, line)
				return nil
			})
			if err != nil || !slices.Equal(got, tt.lines) {
				// Truncate the message for a huge fixture, but keep exact
				// text on the UTF-8 and short-input cases.
				if len(tt.text) < 1000 {
					t.Fatalf("lines = %q, error = %v, want %q", got, err, tt.lines)
				}
				t.Fatalf("got %d lines, want %d identical lines, error = %v", len(got), len(tt.lines), err)
			}
		})
	}
}

func TestSharedForEachLineStreamsAndPropagatesCallbackAndReadErrors(t *testing.T) {
	stop := errors.New("synthetic callback stop")
	later := errors.New("synthetic reader failure")
	input := io.MultiReader(iotest.OneByteReader(strings.NewReader("a\nunterminated")), iotest.ErrReader(later))
	var calls []string
	err := source.ForEachLine(input, func(line string, _ uint64) error {
		calls = append(calls, line)
		return nil
	})
	if !errors.Is(err, later) || !slices.Equal(calls, []string{"a"}) {
		t.Fatalf("non-EOF read error = %v, completed lines = %q", err, calls)
	}

	calls = nil
	input = io.MultiReader(iotest.OneByteReader(strings.NewReader("first\n")), iotest.ErrReader(later))
	err = source.ForEachLine(input, func(line string, _ uint64) error {
		calls = append(calls, line)
		return stop
	})
	if !errors.Is(err, stop) || !slices.Equal(calls, []string{"first"}) {
		t.Fatalf("stream ignored an earlier callback error: err = %v, completed lines = %q", err, calls)
	}
}

func TestSharedOpenInputOrdinaryAndAcceptanceBoundary(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	boundary := filepath.Join(root, "acceptance")
	if err := os.Mkdir(boundary, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "outside.jsonl")
	if err := os.WriteFile(file, []byte("synthetic outside record"), 0600); err != nil {
		t.Fatal(err)
	}
	read, err := source.OpenInput(file, "")
	if err != nil {
		t.Fatal(err)
	}
	b, readErr := io.ReadAll(read)
	closeErr := read.Close()
	if string(b) != "synthetic outside record" || readErr != nil || closeErr != nil {
		t.Fatalf("ordinary read = %q, %v, close %v", b, readErr, closeErr)
	}
	if f, err := source.OpenInput(file, boundary); f != nil || err == nil {
		if f != nil {
			_ = f.Close()
		}
		t.Fatal("acceptance forwarded an outside source")
	}
}
