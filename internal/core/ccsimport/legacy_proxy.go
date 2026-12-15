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
	seen := make(map[string]string)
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
		old, err := m.snap.LegacyClaudeMessageProxy(ctx, donor)
		if err != nil {
			return nil, err
		}
		if old.ID == 0 {
			continue
		}
		value := donor.Aliases[0].Value
		if prior := seen[old.EventKey]; prior != "" && prior != value {
			return nil, errors.New("身份冲突：旧代理别名对应多个捐赠消息")
		}
		seen[old.EventKey] = value
		legacy[i] = old.EventKey
		current, err := m.snap.ClaudeMessageProxy(ctx, value)
		if err != nil {
			return nil, err
		}
		first, second := -1, -1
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
			}
		}
		if first < 0 {
			// A partial snapshot cannot establish that both copies are the same donor.
			if current != "" {
				legacy[i] = current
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
		if index.splits == nil {
			index.splits = make(map[int]*history.ClaudeProxySplit)
		}
		index.splits[first], index.splits[second] = split, split
		m.bindings[second] = history.ClaudeProxyBinding{SessionID: b.SessionID}
	}
	return legacy, nil
}
