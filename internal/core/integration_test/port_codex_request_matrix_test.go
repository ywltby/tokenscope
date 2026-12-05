package integration_test

import (
	"bytes"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/source/codex"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestPortCodexPinnedRequestIdentityMatrix(t *testing.T) {
	at := time.Date(2026, 11, 7, 16, 0, 0, 0, time.UTC)
	const session, rawModel = "s-request", "gpt-5.1"
	u := codexPortUsage{input: 1000, output: 100, write: 100, read: 600, total: 1100}
	u2 := codexPortUsage{input: 2000, output: 200, write: 200, read: 1200, total: 2200}
	u3 := codexPortUsage{input: 3000, output: 300, write: 300, read: 1800, total: 3300}
	v := codexPortUsage{input: 900, output: 200, write: 100, read: 500, total: 1100}
	w := codexPortUsage{input: 800, output: 300, write: 100, read: 400, total: 1100}
	assert := func(t *testing.T, o report.SummaryOptions, s *report.Service, rows int, expected model.TokenCounts) {
		t.Helper()
		r, err := s.Summary(t.Context(), o)
		if err != nil || r.Totals.Requests != uint64(rows) {
			t.Fatalf("summary rows=%d expected %d / %v", r.Totals.Requests, rows, err)
		}
		portAssertBuckets(t, r.Totals.Tokens, expected)
		s.Release(r.QueryID)
	}
	rec := func(sec int, turn, id string, usage codexPortUsage) codexPortLine {
		return codexPortRecord(at.Add(time.Duration(sec)*time.Second), session, turn, id, usage)
	}
	count := func(sec int, last, total codexPortUsage) codexPortLine {
		return codexPortCount(at.Add(time.Duration(sec)*time.Second+2*time.Millisecond), last, total)
	}
	contextFor := func(sec int, turn string) codexPortLine {
		return codexPortMakeLine(at.Add(time.Duration(sec)*time.Second), "turn_context", map[string]any{"turn_id": turn, "model": rawModel, "cwd": codexPortProject})
	}
	type scenario struct {
		name    string
		tail    []codexPortLine
		want    int
		buckets model.TokenCounts
	}
	basic := portTokens(300, 100, 100, 600)
	double := portTokens(600, 200, 200, 1200)
	triple := portTokens(900, 300, 300, 1800)
	data := []scenario{
		{"three_equal_usage_responses_count_separately", []codexPortLine{rec(1, "a", "ra", u), count(1, u, u), rec(2, "b", "rb", u), count(2, u, u2), rec(3, "c", "rc", u), count(3, u, u3)}, 3, triple},
		{"nonadjacent_repeated_usage_counts_each_response", []codexPortLine{rec(1, "a", "ra", u), count(1, u, u), rec(2, "b", "rb", u2), count(2, u2, u3), rec(3, "c", "rc", u), count(3, u, codexPortUsage{input: 4000, output: 400, write: 400, read: 2400, total: 4400})}, 3, portTokens(1200, 400, 400, 2400)},
		{"tool_loop_two_calls_in_one_turn_count_twice", []codexPortLine{rec(1, "loop", "ra", u), count(1, u, u), rec(2, "loop", "rb", u), count(2, u, u2)}, 2, double},
		{"equal_total_different_buckets_keeps_three_requests", []codexPortLine{rec(1, "loop", "ra", u), count(1, u, u), rec(1, "loop", "rb", v), count(1, v, v), rec(1, "loop", "rc", w), count(1, w, w)}, 3, portTokens(900, 600, 300, 1500)},
		{"record_and_token_count_are_one_observation", []codexPortLine{rec(1, "a", "ra", u), count(1, u, u)}, 1, basic},
		{"record_only_yields_one_fact_not_two", []codexPortLine{rec(1, "a", "ra", u)}, 1, basic},
		{"count_only_keeps_legacy_behavior", []codexPortLine{count(1, u, u)}, 1, basic},
		{"consecutive_records_do_not_overwrite_each_other", []codexPortLine{rec(1, "loop", "ra", u), rec(2, "loop", "rb", u2), count(2, u2, u3)}, 2, triple},
		{"unrelated_notification_between_record_and_count_does_not_break_pairing", []codexPortLine{rec(1, "a", "ra", u), codexPortMakeLine(at.Add(time.Second+time.Millisecond), "event_msg", map[string]any{"type": "unrelated_notification"}), count(1, u, u)}, 1, basic},
		{"dangling_strong_observation_does_not_swallow_followup_counts", []codexPortLine{rec(1, "a", "ra", u), contextFor(2, "new"), count(2, u2, u2), count(3, u3, u3)}, 3, portTokens(1800, 600, 600, 3600)},
		{"same_usage_count_only_after_strong_record_without_boundary_is_suppressed", []codexPortLine{rec(1, "a", "ra", u), count(2, u, u)}, 1, basic},
		{"same_usage_count_only_absorbed_by_mirror_origin_despite_boundary", []codexPortLine{rec(1, "a", "ra", u), contextFor(2, "new"), count(2, u, u)}, 2, double},
		{"different_usage_count_only_after_new_turn_boundary_counts", []codexPortLine{rec(1, "a", "ra", u), contextFor(2, "new"), count(2, u2, u2)}, 2, triple},
		{"normal_same_usage_pair_still_counts_once", []codexPortLine{rec(1, "a", "ra", u), count(1, u, u)}, 1, basic},
		{"new_response_pair_after_strong_record_without_count_counts_once", []codexPortLine{rec(1, "a", "ra", u), rec(2, "a", "rb", u2), count(2, u2, u2)}, 2, triple},
	}
	// Reasoning is part of neither the four normalized buckets nor the
	// identity; equally-sized responses with distinct IDs must both survive.
	reasoning := []codexPortLine{rec(1, "a", "ra", u), count(1, u, u), rec(2, "a", "rb", u), count(2, u, u2)}
	for i, value := range []uint64{40, 40, 80, 80} {
		p := reasoning[i]["payload"].(map[string]any)
		usage, ok := p["usage"].(map[string]any)
		if !ok {
			usage = p["info"].(map[string]any)["last_token_usage"].(map[string]any)
		}
		usage["reasoning_output_tokens"] = value
	}
	data = append(data, scenario{"reasoning_difference_with_equal_buckets_counts_both", reasoning, 2, double})
	for _, tc := range data {
		t.Run(tc.name, func(t *testing.T) {
			dir := testutil.RecycledTempDir(t)
			dataDir, logs := filepath.Join(dir, "owned"), filepath.Join(dir, "codex")
			path := filepath.Join(logs, "sessions", "rollout.jsonl")
			lines := append(codexPortStart(at, session, rawModel), tc.tail...)
			body := codexPortJSONL(t, lines)
			parsed, err := codex.Parse(bytes.NewReader(body), path)
			if err != nil || len(parsed.Events) != tc.want {
				t.Fatalf("adapter rows=%d want=%d, %v", len(parsed.Events), tc.want, err)
			}
			portWrite(t, path, string(body))
			opts := portReportOptions(dataDir, []report.SourcePlan{{Agent: model.Codex, Root: logs}})
			s := portService(t)
			assert(t, opts, s, tc.want, tc.buckets)
			if tc.name == "three_equal_usage_responses_count_separately" || tc.name == "same_usage_count_only_absorbed_by_mirror_origin_despite_boundary" || tc.name == "dangling_strong_observation_does_not_swallow_followup_counts" {
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				opts.Refresh = true
				assert(t, opts, portService(t), tc.want, tc.buckets)
			}
		})
	}
	t.Run("new_request_after_revert_counts_again", func(t *testing.T) {
		dir := testutil.RecycledTempDir(t)
		logs, store := filepath.Join(dir, "codex"), filepath.Join(dir, "owned")
		main := append(codexPortStart(at, session, rawModel), rec(1, "a", "ra", u), count(1, u, u), rec(2, "b", "rb", u2), count(2, u2, u3))
		reverted := append(codexPortStart(at.Add(3*time.Second), session, rawModel), rec(4, "c", "rc", u), count(4, u, u))
		for i, body := range [][]codexPortLine{main, reverted} {
			portWrite(t, filepath.Join(logs, "sessions", fmt.Sprintf("rollout-%d.jsonl", i)), string(codexPortJSONL(t, body)))
		}
		opts := portReportOptions(store, []report.SourcePlan{{Agent: model.Codex, Root: logs}})
		s := portService(t)
		assert(t, opts, s, 3, portTokens(1200, 400, 400, 2400))
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		assert(t, opts, portService(t), 3, portTokens(1200, 400, 400, 2400))
	})
	t.Run("duplicated_response_copy_counts_once", func(t *testing.T) {
		dir := testutil.RecycledTempDir(t)
		logs, store := filepath.Join(dir, "codex"), filepath.Join(dir, "owned")
		a := append(codexPortStart(at, session, rawModel), rec(1, "a", "ra", u), count(1, u, u))
		b := append(codexPortStart(at, session, rawModel), rec(3, "b", "rb", u), count(3, u, u))
		for i, body := range [][]codexPortLine{a, a, b} {
			portWrite(t, filepath.Join(logs, "sessions", fmt.Sprintf("rollout-%d.jsonl", i)), string(codexPortJSONL(t, body)))
		}
		opts := portReportOptions(store, []report.SourcePlan{{Agent: model.Codex, Root: logs}})
		assert(t, opts, portService(t), 2, double)
	})
	t.Run("legacy_fork_copied_parent_counts_once_child_counts_again", func(t *testing.T) {
		dir := testutil.RecycledTempDir(t)
		logs, store := filepath.Join(dir, "codex"), filepath.Join(dir, "owned")
		parent := append(codexPortStart(at, session, rawModel), rec(1, "a", "ra", u), count(1, u, u))
		child := append([]codexPortLine{codexPortStart(at.Add(2*time.Second), "s-child", rawModel)[0]}, parent...)
		child = append(child, contextFor(2, "b"), codexPortRecord(at.Add(3*time.Second), "s-child", "b", "rb", u), count(3, u, u))
		portWrite(t, filepath.Join(logs, "sessions", "rollout-parent.jsonl"), string(codexPortJSONL(t, parent)))
		portWrite(t, filepath.Join(logs, "sessions", "rollout-child.jsonl"), string(codexPortJSONL(t, child)))
		opts := portReportOptions(store, []report.SourcePlan{{Agent: model.Codex, Root: logs}})
		assert(t, opts, portService(t), 2, double)
	})
	t.Run("same_usage_count_only_after_boundary_with_existing_unrelated_fact", func(t *testing.T) {
		dir := testutil.RecycledTempDir(t)
		logs, store := filepath.Join(dir, "codex"), filepath.Join(dir, "owned")
		other := append(codexPortStart(at, "s-other", rawModel), codexPortRecord(at.Add(time.Second), "s-other", "a", "other-r", u))
		portWrite(t, filepath.Join(logs, "sessions", "rollout-other.jsonl"), string(codexPortJSONL(t, other)))
		opts := portReportOptions(store, []report.SourcePlan{{Agent: model.Codex, Root: logs}})
		s := portService(t)
		assert(t, opts, s, 1, basic)
		both := append(codexPortStart(at, session, rawModel), rec(1, "a", "ra", u), contextFor(2, "b"), count(2, u, u))
		portWrite(t, filepath.Join(logs, "sessions", "rollout-boundary.jsonl"), string(codexPortJSONL(t, both)))
		assert(t, opts, s, 3, triple)
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		assert(t, opts, portService(t), 3, triple)
	})
	for _, kind := range []string{"truncated_file_appended_recounts_consistently", "same_usage_count_only_after_boundary_batched_and_rescanned_stays_exact"} {
		t.Run(kind, func(t *testing.T) {
			dir := testutil.RecycledTempDir(t)
			logs, store := filepath.Join(dir, "codex"), filepath.Join(dir, "owned")
			path := filepath.Join(logs, "sessions", "rollout-append.jsonl")
			a := append(codexPortStart(at, session, rawModel), rec(1, "a", "ra", u))
			b := []codexPortLine{contextFor(2, "new"), count(2, u, u)}
			if kind == "truncated_file_appended_recounts_consistently" {
				a = append(a, count(1, u, u))
				b = []codexPortLine{rec(2, "b", "rb", u), count(2, u, u2)}
			}
			portWrite(t, path, string(codexPortJSONL(t, a)))
			opts := portReportOptions(store, []report.SourcePlan{{Agent: model.Codex, Root: logs}})
			s := portService(t)
			assert(t, opts, s, 1, basic)
			portWrite(t, path, string(codexPortJSONL(t, append(slices.Clone(a), b...))))
			assert(t, opts, s, 2, double)
			opts.Refresh = true
			assert(t, opts, s, 2, double)
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			assert(t, opts, portService(t), 2, double)
		})
	}
}
