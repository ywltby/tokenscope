package ccsimport

import (
	"context"

	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
)

// Older imports could give several different messages to the first proxy.
// Include new donations still sharing an owner after ordinary distribution.
// Reopen only a fully reproduced set of historical claims.
// Another proxy may be part of that same allocation, even when it got
// just one message. Never reopen an independent, later assignment.
func (m proxyMatcher) reconcile(ctx context.Context, donations []proxyDonation, legacyGroups map[int]bool) error {
	if m.snap == nil {
		return nil
	}
	fixed := make(map[int][]int)
	assigned := make(map[int]int)
	for i, d := range donations {
		assigned[d.proxy]++
		if d.fixed && len(m.proxies[proxyKey(&m.rows[d.donor])]) > 1 {
			fixed[d.proxy] = append(fixed[d.proxy], i)
		}
	}
	if len(fixed) == 0 && len(legacyGroups) == 0 {
		return nil
	}
	type group struct {
		batches map[int64]bool
		fresh   bool
		review  bool
		donors  []int
	}
	groups := make(map[proxyFingerprint]*group)
	for p, n := range assigned {
		if n < 2 {
			continue
		}
		key := proxyKey(&m.rows[p])
		if groups[key] == nil {
			groups[key] = &group{batches: make(map[int64]bool)}
		}
		if n > len(fixed[p]) {
			groups[key].fresh = true
		}
	}
	claims := make(map[int]*history.ClaudeProxyClaims)
	declared := make(map[string][]history.EventWrite)
	for _, p := range m.declared {
		if groups[proxyKey(&m.rows[p])] == nil {
			continue
		}
		w, err := requestWrite(model.ClaudeCode, &m.rows[p], LogicalSource)
		if err != nil {
			return err
		}
		owner, err := m.snap.ClaudeDeclarationOwner(ctx, w)
		if err != nil {
			return err
		}
		if owner != "" {
			declared[owner] = append(declared[owner], w)
		}
	}
	for p, indices := range fixed {
		if len(indices) < 2 {
			continue
		}
		claim, err := m.proxyClaims(ctx, p, indices, donations, declared)
		if err != nil {
			return err
		}
		if claim != nil {
			claims[p] = claim
			g := groups[proxyKey(&m.rows[p])]
			g.batches[claim.Generation()] = true
			g.review = true
		}
	}
	for p, indices := range fixed {
		g := groups[proxyKey(&m.rows[p])]
		if g == nil || len(indices) != 1 || !g.fresh && len(g.batches) == 0 {
			continue
		}
		claim, err := m.proxyClaims(ctx, p, indices, donations, declared)
		if err != nil {
			return err
		}
		if claim != nil && (g.batches[claim.Generation()] || g.fresh && claim.CanReassign()) {
			claims[p] = claim
			g.review = true
		}
	}
	// An unmatched new message can be several edges away from the
	// historical singleton it needs to displace. Start at the contested
	// proxy and include all reproducible claims in that component.
	for i, d := range donations {
		key := proxyKey(&m.rows[d.donor])
		if g := groups[key]; g != nil && g.review && (!d.fixed || claims[d.proxy] != nil) {
			g.donors = append(g.donors, i)
		}
	}
	for key, g := range groups {
		if !g.review {
			continue
		}
		// Load each durable binding once, before traversing the implicit graph.
		var available []int
		for _, p := range m.proxies[key] {
			if claims[p] == nil {
				if len(fixed[p]) != 0 {
					continue
				}
				b, err := m.binding(ctx, p)
				if err != nil {
					return err
				}
				if b.Claimed {
					continue
				}
			}
			available = append(available, p)
		}
		matches := func(i, p int) bool {
			donor := &m.rows[donations[i].donor]
			return proxyUsageMatches(&m.rows[p], donor) && !proxyDonationConflict(&m.rows[p], donor) &&
				(claims[p] != nil || !m.bindings[p].Conflicts(*donor.SessionID, (*donor.RequestID)[len(sessionRequestIDPrefix):]))
		}
		seen := make(map[int]bool)
		for _, start := range g.donors {
			if seen[start] || assigned[donations[start].proxy] < 2 {
				continue
			}
			assignment, err := uniqueProxyComponent(ctx, start, g.donors, available, seen, matches)
			if err != nil {
				return err
			}
			// A connected component can include older or later donations
			// with the same usage. Such an owner must stay where it is.
			if !sameAllocation(assignment, donations, claims, assigned) {
				continue
			}
			for i, p := range assignment {
				d := &donations[i]
				if d.fixed {
					delete(legacyGroups, d.proxy)
				}
				if d.fixed && d.proxy != p {
					d.previous = claims[d.proxy]
				}
				d.proxy, d.fixed = p, true
			}
		}
	}
	// A missing session row may be represented by another proxy's own
	// declaration. History must prove every unresolved group as a unit.
	return nil
}

func (m proxyMatcher) proxyClaims(ctx context.Context, p int, indices []int, donations []proxyDonation, declared map[string][]history.EventWrite) (*history.ClaudeProxyClaims, error) {
	w, err := requestWrite(model.ClaudeCode, &m.rows[p], LogicalSource)
	if err != nil {
		return nil, err
	}
	donors := make([]history.EventWrite, len(indices))
	for n, i := range indices {
		donors[n], err = requestWrite(model.ClaudeCode, &m.rows[donations[i].donor], LogicalSource)
		if err != nil {
			return nil, err
		}
	}
	return m.snap.ClaudeProxyClaims(ctx, w, donors, declared[w.EventKey])
}

func sameAllocation(assignment map[int]int, donations []proxyDonation, claims map[int]*history.ClaudeProxyClaims, assigned map[int]int) bool {
	batches := make(map[int64]bool)
	fresh := false
	for i, p := range assignment {
		d := donations[i]
		if !d.fixed && assigned[d.proxy] > 1 {
			fresh = true
		}
		if d.fixed && d.proxy != p && claims[d.proxy].Multiple() {
			batches[claims[d.proxy].Generation()] = true
		}
	}
	for i, p := range assignment {
		d := donations[i]
		if d.fixed && d.proxy != p {
			c := claims[d.proxy]
			if !batches[c.Generation()] && (!fresh || !c.CanReassign() || len(batches) != 0) {
				return false
			}
		}
	}
	return true
}

// A unique complete matching must have a donor with only one choice:
// otherwise following alternative edges reaches a cycle or an unused proxy.
// Peel such choices within one connected component. A tie elsewhere in the
// same fingerprint should not prevent a correction. Store degrees and the
// XOR of remaining indices instead of an unbounded adjacency matrix.
func uniqueProxyComponent(ctx context.Context, start int, donors, proxies []int, seen map[int]bool, matches func(int, int) bool) (map[int]int, error) {
	type choices struct{ count, xor int }
	options := make(map[int]choices)
	visited := make(map[int]bool)
	component := []int{start}
	seen[start] = true
	var singles []int
	for head := 0; head < len(component); head++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		i := component[head]
		var c choices
		for _, p := range proxies {
			if !matches(i, p) {
				continue
			}
			c.count++
			c.xor ^= p
			if visited[p] {
				continue
			}
			visited[p] = true
			for _, j := range donors {
				if !seen[j] && matches(j, p) {
					seen[j] = true
					component = append(component, j)
				}
			}
		}
		options[i] = c
		if c.count == 1 {
			singles = append(singles, i)
		}
	}
	assignment := make(map[int]int, len(component))
	for head := 0; head < len(singles); head++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		i := singles[head]
		c := options[i]
		if c.count != 1 {
			return nil, nil
		}
		assignment[i] = c.xor
		delete(options, i)
		for j, remaining := range options {
			if matches(j, c.xor) {
				remaining.count--
				remaining.xor ^= c.xor
				options[j] = remaining
				if remaining.count == 1 {
					singles = append(singles, j)
				}
			}
		}
	}
	if len(options) != 0 {
		return nil, nil
	}
	return assignment, nil
}
