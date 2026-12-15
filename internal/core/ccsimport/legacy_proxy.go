package ccsimport

import (
	"context"
	"errors"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
)

// Resolve older spellings before selecting any first choices. An interrupted
// upgrade may free a proxy needed by an earlier donor in this same file.
func (m proxyMatcher) legacyOwners(ctx context.Context, valid []int, index *proxyIndex) (map[int]string, error) {
	if m.snap == nil {
		return nil, nil
	}
	legacy := make(map[int]string)
	type candidate struct {
		index, proxy int
		value        string
		otherSession bool
	}
	ambiguous := make(map[string][]candidate)
	upgraded := make(map[string][]int)
	for _, i := range valid {
		row := &m.rows[i]
		if !history.CCSSessionSource(row.DataSource) || len(m.proxies[proxyKey(row)]) == 0 || row.SessionID == nil || row.RequestID == nil ||
			(!strings.Contains(*row.SessionID, "|") && !strings.Contains(*row.RequestID, "|")) {
			continue
		}
		donor, err := requestWrite(model.ClaudeCode, row, LogicalSource)
		if err != nil {
			return nil, err
		}
		old, multiple, err := m.snap.LegacyClaudeMessageProxy(ctx, donor)
		if err != nil {
			return nil, err
		}
		if old.ID == 0 {
			if len(donor.Aliases) == 1 && len(m.proxies[proxyKey(row)]) > 1 {
				wire := *donor.SessionID + "|" + *donor.RecordID
				upgraded[wire] = append(upgraded[wire], i)
			}
			continue
		}
		value := donor.Aliases[0].Value
		current, err := m.snap.ClaudeMessageProxy(ctx, value)
		if err != nil {
			return nil, err
		}
		// With no original session, a matching wire could be an entirely
		// different tuple. A canonical proxy is independent evidence.
		if old.SessionID == nil && current != "" {
			legacy[i] = current
			continue
		}
		first, second := -1, -1
		otherSession := false
		for _, p := range m.proxies[proxyKey(row)] {
			proxy := &m.rows[p]
			if !proxyUsageMatches(proxy, row) || proxyDonationConflict(proxy, row) {
				continue
			}
			switch requestKey(LogicalSource, proxy) {
			case old.EventKey:
				first = p
			case current:
				second = p
			default:
				otherSession = otherSession || proxy.SessionID != nil && *proxy.SessionID == *donor.SessionID
			}
		}
		legacy[i] = old.EventKey
		if first < 0 {
			// A partial snapshot cannot establish that both copies are the same donor.
			if current != "" {
				legacy[i] = current
			} else if old.SessionID == nil && otherSession {
				delete(legacy, i)
			}
			continue
		}
		a, err := requestWrite(model.ClaudeCode, &m.rows[first], LogicalSource)
		if err != nil {
			return nil, err
		}
		if !old.MatchesCCSSource(a) {
			return nil, errors.New("身份冲突：捐赠消息对应的旧代理内容已变化")
		}
		if multiple {
			if index.legacyGroups == nil {
				index.legacyGroups = make(map[int]bool)
			}
			index.legacyGroups[first] = true
		}
		if old.SessionID == nil {
			wire := *donor.SessionID + "|" + *donor.RecordID
			ambiguous[wire] = append(ambiguous[wire], candidate{i, first, value, otherSession})
			continue
		}
		if second < 0 {
			if current != "" {
				legacy[i] = current
			}
			continue
		}
		b, err := requestWrite(model.ClaudeCode, &m.rows[second], LogicalSource)
		if err != nil {
			return nil, err
		}
		split, err := m.snap.ClaudeProxySplit(ctx, a, b, donor)
		if err != nil {
			return nil, err
		}
		m.split(index, first, second, split)
	}
	for _, pair := range upgraded {
		if len(pair) == 2 && proxyKey(&m.rows[pair[0]]) == proxyKey(&m.rows[pair[1]]) {
			if err := m.recoverCollision(ctx, pair, index, legacy); err != nil {
				return nil, err
			}
		}
	}
	for _, group := range ambiguous {
		first := group[0]
		collision := false
		for _, c := range group {
			collision = collision || c.value != first.value
		}
		if !collision && (!first.otherSession || index.legacyGroups[first.proxy]) {
			// Reconcile a multi-message owner as one complete set, even
			// when an individual donor could use an explicit session.
			continue
		}
		value, err := m.uniqueLegacyMessage(ctx, valid, first.index, first.proxy)
		if err != nil {
			return nil, err
		}
		matched := false
		for _, c := range group {
			if c.value != value {
				delete(legacy, c.index)
			} else {
				matched = true
			}
		}
		// A single candidate in a partial snapshot may have a competing
		// explicit session. Without a unique proof, keep the old alias
		// intact and let ordinary distribution use available proxies.
		if collision && !matched {
			return nil, errors.New("身份冲突：旧代理别名对应多个捐赠消息")
		}
	}
	return legacy, nil
}

func (m proxyMatcher) split(index *proxyIndex, first, second int, split *history.ClaudeProxySplit) {
	if index.splits == nil {
		index.splits = make(map[int]*history.ClaudeProxySplit)
	}
	index.splits[first], index.splits[second] = split, split
	m.bindings[second] = history.ClaudeProxyBinding{SessionID: m.rows[second].SessionID}
}

// A legacy wire shared by two tuples may already have been replaced with
// the wrong canonical spelling. The unowned tuple must require the anonymous
// proxy, and the other must have exactly one explicit alternative.
func (m proxyMatcher) recoverCollision(ctx context.Context, pair []int, index *proxyIndex, legacy map[int]string) error {
	var owned, free int
	var owner string
	for _, i := range pair {
		a := sessionRowAliases(model.ClaudeCode, &m.rows[i])
		if len(a) != 1 {
			return nil
		}
		key, err := m.snap.ClaudeMessageProxy(ctx, a[0].Value)
		if err != nil {
			return err
		}
		if key == "" {
			free = i
			continue
		}
		if owner != "" {
			return nil
		}
		owned, owner = i, key
	}
	if owner == "" {
		return nil
	}
	x, y := &m.rows[free], &m.rows[owned]
	first, second := -1, -1
	for _, p := range m.proxies[proxyKey(x)] {
		proxy := &m.rows[p]
		matchX := proxyUsageMatches(proxy, x) && !proxyDonationConflict(proxy, x)
		matchY := proxyUsageMatches(proxy, y) && !proxyDonationConflict(proxy, y)
		if requestKey(LogicalSource, proxy) == owner {
			if second >= 0 || !matchX || !matchY || proxy.SessionID != nil && *proxy.SessionID != "" {
				return nil
			}
			second = p
		} else if matchX {
			return nil
		} else if matchY {
			if first >= 0 || proxy.SessionID == nil || *proxy.SessionID != *y.SessionID {
				return nil
			}
			first = p
		}
	}
	if first < 0 || second < 0 || index.splits[first] != nil || index.splits[second] != nil {
		return nil
	}
	a, err := requestWrite(model.ClaudeCode, &m.rows[first], LogicalSource)
	if err != nil {
		return err
	}
	b, err := requestWrite(model.ClaudeCode, &m.rows[second], LogicalSource)
	if err != nil {
		return err
	}
	donor, err := requestWrite(model.ClaudeCode, y, LogicalSource)
	if err != nil {
		return err
	}
	split, err := m.snap.PriorClaudeSplit(ctx, a, b, donor)
	if err != nil || split == nil {
		return err
	}
	legacy[owned], legacy[free] = a.EventKey, b.EventKey
	m.split(index, first, second, split)
	return nil
}

// A concatenated alias can have several possible splits. Determine the
// tuple forced onto this owner by the whole component, with established
// canonical owners pinned. Do not break ties by reading order.
func (m proxyMatcher) uniqueLegacyMessage(ctx context.Context, valid []int, start, owner int) (string, error) {
	key := proxyKey(&m.rows[start])
	var donors []int
	values := make(map[int]string)
	pinned := make(map[int]string)
	seen := make(map[string]bool)
	for _, i := range valid {
		r := &m.rows[i]
		if proxyKey(r) != key || !history.CCSSessionSource(r.DataSource) {
			continue
		}
		a := sessionRowAliases(model.ClaudeCode, r)
		if len(a) != 1 || seen[a[0].Value] {
			continue
		}
		value := a[0].Value
		current, err := m.snap.ClaudeMessageProxy(ctx, value)
		if err != nil {
			return "", err
		}
		seen[value], values[i], pinned[i] = true, value, current
		donors = append(donors, i)
	}
	for _, p := range m.proxies[key] {
		if _, err := m.binding(ctx, p); err != nil {
			return "", err
		}
	}
	matches := func(i, p int) bool {
		d, proxy := &m.rows[i], &m.rows[p]
		b := m.bindings[p]
		if pinned[i] != "" {
			if requestKey(LogicalSource, proxy) != pinned[i] {
				return false
			}
		} else if b.Claimed && p != owner {
			return false
		}
		return proxyUsageMatches(proxy, d) && !proxyDonationConflict(proxy, d) &&
			!b.Conflicts(*d.SessionID, strings.TrimPrefix(*d.RequestID, sessionRequestIDPrefix))
	}
	assignment, err := uniqueProxyComponent(ctx, start, donors, m.proxies[key], make(map[int]bool), matches)
	if err != nil {
		return "", err
	}
	for i, p := range assignment {
		if p == owner {
			return values[i], nil
		}
	}
	return "", nil
}
