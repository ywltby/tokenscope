package integration_test

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func regroupLine(session string, step int) string {
	return strings.NewReplacer(
		"15:00:00", fmt.Sprintf("15:00:0%d", step),
		`"uuid":"uuid"`, fmt.Sprintf(`"uuid":"step%d"`, step),
		`"input_tokens":7`, fmt.Sprintf(`"input_tokens":%d`, 7+10*step),
	).Replace(claudeWinnerLine(session, "C:/"+session, 7, true))
}

// Each round lists only changed files. The map of expected winners is
// session -> input tokens. Each request also has three output tokens.
func TestClaudeRegroupAcrossScans(t *testing.T) {
	parent := testutil.RecycledTempDir(t)
	type round struct {
		files map[string]string
		want  map[string]int
	}
	check := func(name string, rounds ...round) {
		t.Run(name, func(t *testing.T) {
			root := filepath.Join(parent, name)
			opts := claudeWinnerOptions(t, root, "owned")
			svc := portService(t)
			assert := func(phase string, want map[string]int) {
				t.Helper()
				s, err := svc.Summary(t.Context(), opts)
				if err != nil {
					t.Fatalf("%s: %v", phase, err)
				}
				defer svc.Release(s.QueryID)
				page, err := svc.QueryEvents(t.Context(), s.QueryID, query.EventFilter{})
				if err != nil {
					t.Fatal(err)
				}
				tokens, micros := 0, 0
				for _, input := range want {
					tokens += input + 3
					micros += input + 6
				}
				dollars := func(v int) string { return strings.TrimRight(fmt.Sprintf("0.%06d", v), "0") }
				if s.Totals.Requests != uint64(len(want)) || len(page.Rows) != len(want) ||
					s.Totals.Tokens.Total().String() != fmt.Sprint(tokens) || s.Totals.CostUSD.String() != dollars(micros) || len(s.Warnings) != 0 {
					t.Errorf("%s: got %d requests, %s tokens, %s USD, %v, want %v (%d tokens, %s USD)",
						phase, s.Totals.Requests, s.Totals.Tokens.Total(), s.Totals.CostUSD.String(), s.Warnings, want, tokens, dollars(micros))
				}
				seen := make(map[string]bool)
				for _, r := range page.Rows {
					in, ok := want[r.SessionID]
					project := "C:/" + r.SessionID
					if !ok || seen[r.SessionID] || r.Project != project || r.SessionInitialCWD == nil || *r.SessionInitialCWD != project ||
						r.EventCWD == nil || *r.EventCWD != project || r.Input.String() != fmt.Sprint(in) || r.Output.String() != "3" ||
						r.CostUSD == nil || r.CostUSD.String() != dollars(in+6) {
						t.Errorf("%s: wrong winner for %v: %+v", phase, want, r)
					}
					seen[r.SessionID] = true
				}
			}
			for i, r := range rounds {
				for file, contents := range r.files {
					portWrite(t, filepath.Join(root, "logs", file+".jsonl"), contents)
				}
				assert(fmt.Sprintf("round %d", i), r.want)
			}
			final := rounds[len(rounds)-1].want
			assert("repeat", final)
			for _, phase := range []string{"restart", "forced", "cold"} {
				if phase != "forced" {
					if err := svc.Close(); err != nil {
						t.Fatal(err)
					}
					svc = portService(t)
				}
				if phase == "cold" {
					opts = claudeWinnerOptions(t, root, "cold")
				}
				opts.Refresh = phase == "forced"
				assert(phase, final)
			}
		})
	}

	a, b, c, d := regroupLine("a", 0), regroupLine("b", 0), regroupLine("c", 0), regroupLine("d", 0)
	c1, d1 := regroupLine("c", 1), regroupLine("d", 1)
	a2, b2, c2, d2 := regroupLine("a", 2), regroupLine("b", 2), regroupLine("c", 2), regroupLine("d", 2)
	shared := round{map[string]string{"a": a, "b": b}, map[string]int{"a": 7}}
	first := round{map[string]string{"a": a}, map[string]int{"a": 7}}
	second := round{map[string]string{"b": b}, map[string]int{"a": 7, "b": 7}}
	two := round{map[string]string{"a": a, "b": b, "c": c1, "d": d1}, map[string]int{"a": 7, "c": 17}}
	check("common-prefix",
		round{map[string]string{"a": a, "b": b, "c": c, "d": d}, map[string]int{"a": 7}},
		round{map[string]string{"c": c + c1, "d": d + d1}, map[string]int{"a": 7, "c": 17}},
		round{map[string]string{"b": b + b2, "c": c + c1 + c2}, map[string]int{"a": 7, "d": 17, "b": 27}})
	check("split-and-merge",
		round{map[string]string{"a": a, "b": b, "c": c1}, map[string]int{"a": 7, "c": 17}},
		round{map[string]string{"a": a + a2, "c": c1 + c2}, map[string]int{"b": 7, "a": 27}})
	check("merge-with-unchanged", two,
		round{map[string]string{"b": b + regroupLine("b", 1)}, map[string]int{"a": 7, "b": 17}})
	b1 := regroupLine("b", 1)
	check("delayed-step", two,
		round{map[string]string{"b": b + b1, "c": c1 + c2, "d": d1 + d2}, map[string]int{"a": 7, "b": 17, "c": 27}})
	check("delayed-step-solo",
		round{map[string]string{"a": a, "b": b, "c": c1}, map[string]int{"a": 7, "c": 17}},
		round{map[string]string{"b": b + b1, "c": c1 + c2}, map[string]int{"a": 7, "b": 17, "c": 27}})
	check("delayed-two-splits", two,
		round{map[string]string{"b": b + b1, "c": c1 + c2, "d": d1 + regroupLine("d", 3)}, map[string]int{"a": 7, "b": 17, "c": 27, "d": 37}})
	check("delayed-no-split", two,
		round{map[string]string{"a": a + regroupLine("a", 1), "b": b + b1, "c": c1 + c2, "d": d1 + d2}, map[string]int{"a": 17, "c": 27}})
	check("delayed-missing-uuid", two,
		round{map[string]string{"b": b + b1, "c": c1 + strings.Replace(c2, `"uuid":"step2",`, "", 1), "d": d1 + d2}, map[string]int{"a": 7, "b": 17, "c": 27, "d": 27}})
	e2, f2 := regroupLine("e", 2), regroupLine("f", 2)
	check("delayed-chain",
		round{map[string]string{"a": a, "b": b, "c": c1, "d": d1, "e": e2, "f": f2}, map[string]int{"a": 7, "c": 17, "e": 27}},
		round{map[string]string{"b": b + b1, "c": c1 + c2, "d": d1 + d2, "e": e2 + regroupLine("e", 3), "f": f2 + regroupLine("f", 3)}, map[string]int{"a": 7, "b": 17, "c": 27, "e": 37}})
	a1 := regroupLine("a", 1)
	check("delayed-reverse",
		round{map[string]string{"a": a1, "b": b1, "c": c, "d": d}, map[string]int{"a": 17, "c": 7}},
		round{map[string]string{"a": a1 + a2, "b": b1 + regroupLine("b", 3), "d": d + d1}, map[string]int{"a": 27, "b": 37, "c": 7, "d": 17}})
	check("delayed-new", two,
		round{map[string]string{"e": regroupLine("e", 1), "c": c1 + c2, "d": d1 + d2}, map[string]int{"a": 7, "c": 27, "e": 17}})
	check("rejoin-and-split", two,
		round{map[string]string{"a": a + a2, "b": b + b2, "c": c1 + c2, "d": d1 + d2}, map[string]int{"a": 27}},
		round{map[string]string{"c": c1 + c2 + regroupLine("c", 3)}, map[string]int{"a": 27, "c": 37}})
	check("two-anchors", two,
		round{map[string]string{"a": a + a2, "c": c1 + c2, "b": b + regroupLine("b", 3), "d": d1 + regroupLine("d", 3)}, map[string]int{"a": 27, "b": 37}})
	for _, key := range []string{`"uuid":"step0",`, `"requestId":"request",`} {
		field := strings.Split(key, `"`)[1]
		without := strings.Replace(a, key, "", 1)
		check("retire-"+field, first, round{map[string]string{"a": a + without}, first.want}, second)
		check("missing-"+field, shared,
			round{map[string]string{"extra": strings.Replace(regroupLine("a", 1), strings.Replace(key, "step0", "step1", 1), "", 1)}, map[string]int{"a": 17, "b": 7}})
	}
	check("stale-loser", first, round{map[string]string{"0": strings.Replace(a, `"uuid":"step0",`, "", 1)}, first.want},
		round{second.files, first.want})
	check("changed-proof", first, round{map[string]string{"a": a + strings.Replace(a, "step0", "another", 1)}, first.want}, second)
}

func TestClaudeDelayedCopyWaitsForOriginalMembership(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	opts := claudeWinnerOptions(t, root, "owned")
	svc := portService(t)
	write := func(session, content string) {
		t.Helper()
		portWrite(t, filepath.Join(root, "logs", session+".jsonl"), content)
	}
	check := func(phase string, requests uint64, tokens string, warning bool) {
		t.Helper()
		s, err := svc.Summary(t.Context(), opts)
		if err != nil {
			t.Fatal(err)
		}
		defer svc.Release(s.QueryID)
		if s.Totals.Requests != requests || s.Totals.Tokens.Total().String() != tokens || (len(s.Warnings) != 0) != warning {
			t.Fatalf("%s: got %d requests, %s tokens, warnings=%v", phase, s.Totals.Requests, s.Totals.Tokens.Total(), s.Warnings)
		}
	}
	write("a", regroupLine("a", 0))
	write("b", regroupLine("b", 0))
	write("c", regroupLine("c", 1))
	write("d", regroupLine("d", 1))
	check("initial", 2, "30", false)

	// b now claims the copy key for step 1, but the former group c+d
	// has lost one of its original observations. No partial handoff.
	write("b", regroupLine("b", 0)+regroupLine("b", 1))
	write("c", regroupLine("c", 1)+regroupLine("c", 2))
	write("d", "\n")
	check("missing member", 2, "30", true)
	write("d", regroupLine("d", 2))
	check("missing origin", 2, "30", true)
	write("d", regroupLine("d", 1)+regroupLine("d", 2))
	check("restored", 3, "60", false)
	opts.Refresh = true
	check("forced", 3, "60", false)
}
