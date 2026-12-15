package history

import (
	"math"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
)

func TestClaudeProxyCorrectionChains(t *testing.T) {
	// Two chains, including an inserted destination. A terminal moves
	// intact, so only the exposed and covered raw payloads contribute.
	moves := make(proxyMoves)
	transfer := func(id int64, from, to string, before, after model.TokenCounts) {
		c := &ClaudeProxyClaims{native: &Row{}, proxy: EventWrite{EventKey: from, Tokens: before}}
		moves[id] = &EventWrite{EventKey: to, Tokens: after, PreviousProxy: c}
	}
	maximum := model.TokenCounts{Input: math.MaxUint64, CacheWrite: 30}
	middle := model.TokenCounts{Output: math.MaxUint64, CacheRead: math.MaxUint64}
	transfer(1, "a", "b", maximum, middle)
	transfer(2, "b", "c", middle, model.TokenCounts{Input: 2, Output: 10})
	transfer(3, "d", "e", maximum, model.TokenCounts{CacheWrite: 50, CacheRead: 5})
	change := moves.corrections(nil)
	up, down := change.IncreasedTokens, change.DecreasedTokens
	if up.Input.String() != "36893488147419103228" || up.CacheWrite.String() != "10" || !up.Output.IsZero() || !up.CacheRead.IsZero() ||
		down.Output.String() != "10" || down.CacheRead.String() != "5" || !down.Input.IsZero() || !down.CacheWrite.IsZero() {
		t.Fatalf("wrong per-bucket net changes: +%v -%v", up, down)
	}
	for _, key := range []string{"d", "b", "c", "a"} {
		if change.report(key, Unchanged) != Update {
			t.Fatalf("missing update for %s", key)
		}
	}
	if change.report("e", Insert) != Insert || change.report("e", Unchanged) != Unchanged || change.report("b", Stale) != Stale || change.Corrected != 4 {
		t.Fatalf("new or repeated keys changed the correction count: %+v", change)
	}
}
