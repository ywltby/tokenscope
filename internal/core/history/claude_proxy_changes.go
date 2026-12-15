package history

import "github.com/ywltby/tokenscope/internal/core/model"

// ImportCorrections accounts for usage changes outside ordinary row writes.
// Corrected counts existing requests and is included in Updated.
type ImportCorrections struct {
	Corrected                        uint64
	IncreasedTokens, DecreasedTokens model.BigTokenCounts
	affected                         map[string]bool
}

// A transfer preserves the native payload exactly. The released proxy's
// verified usage returns, and the receiving proxy's usage is covered.
// Summing the two sides before subtracting cancels intermediate proxies
// in a chain. Insertions and separate merges keep their own accounting.
func (moves proxyMoves) corrections(writes []EventWrite) ImportCorrections {
	var out ImportCorrections
	var restored, covered model.BigTokenCounts
	move := func(from, to EventWrite) {
		if out.affected == nil {
			out.affected = make(map[string]bool)
		}
		out.affected[from.EventKey], out.affected[to.EventKey] = true, true
		restored = restored.AddCounts(from.Tokens)
		covered = covered.AddCounts(to.Tokens)
	}
	for _, w := range moves {
		if r := w.PreviousProxy.overwritten; r != nil {
			old, _ := r.TokensParsed() // Already checked against the exact session.
			proxy := w.PreviousProxy.proxy
			move(proxy, EventWrite{EventKey: proxy.EventKey, Tokens: old})
		}
		if w.PreviousProxy.native != nil {
			move(w.PreviousProxy.proxy, *w)
		}
	}
	for i := range writes {
		if d := writes[i].declaration; d != nil && writes[i].EventKey == d.declared.EventKey && !rowContentEqual(d.before, d.plain) {
			move(d.plain, d.declared)
		}
		if p := writes[i].cacheRepair; p != nil {
			old, _ := p.sender.TokensParsed() // Verified while preparing the repair.
			move(writes[i], EventWrite{EventKey: writes[i].EventKey, Tokens: old})
		}
		p := writes[i].ProxySplit
		if p != nil && len(p.nativeKeys) > 0 && writes[i].EventKey == p.first.EventKey {
			move(p.second, p.first)
		}
	}
	out.IncreasedTokens = positiveDifference(restored, covered)
	out.DecreasedTokens = positiveDifference(covered, restored)
	return out
}

func positiveDifference(a, b model.BigTokenCounts) (diff model.BigTokenCounts) {
	diff.Input, _ = a.Input.Sub(b.Input)
	diff.Output, _ = a.Output.Sub(b.Output)
	diff.CacheWrite, _ = a.CacheWrite.Sub(b.CacheWrite)
	diff.CacheRead, _ = a.CacheRead.Sub(b.CacheRead)
	return diff
}

// Count each affected key once without changing what the regular writer
// does to the projected row. A new destination remains an insertion.
func (c *ImportCorrections) report(key string, class WriteClass) WriteClass {
	if !c.affected[key] {
		return class
	}
	delete(c.affected, key)
	if class == Insert || class == OverlapCandidate {
		return class
	}
	c.Corrected++
	return Update
}
