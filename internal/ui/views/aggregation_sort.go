package views

import (
	"cmp"
	"slices"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/bigint"
	"github.com/ywltby/tokenscope/locales"
)

const (
	groupNameColumn = iota
	groupInputColumn
	groupOutputColumn
	groupWriteColumn
	groupReadColumn
	groupRequestsColumn
	groupCostColumn
)

type aggregationSort struct {
	column     int
	descending bool
	by         aggregate.GroupBy
	queryID    string
	lang       string
	first      *aggregate.Group
	order      []int
}

func (s *aggregationSort) toggle(column int) {
	if s.column == column {
		s.descending = !s.descending
	} else {
		s.column, s.descending = column, column != groupNameColumn
	}
	s.order = nil
}

// The immutable summary also feeds the chart. Sort only an index, before the
// table reveals its first batch, and reuse it across frames of this snapshot.
func (s *aggregationSort) rows(groups []aggregate.Group, by aggregate.GroupBy, queryID, lang string, m locales.Messages) []int {
	if s.by != by {
		*s = aggregationSort{by: by}
	}
	var first *aggregate.Group
	if len(groups) != 0 {
		first = &groups[0]
	}
	if s.queryID == queryID && s.lang == lang && s.first == first && len(s.order) == len(groups) {
		return s.order
	}
	s.first, s.queryID, s.lang = first, queryID, lang
	s.order = make([]int, len(groups))
	for i := range s.order {
		s.order[i] = i
	}

	var names []string
	var inputs []bigint.BigUint
	switch s.column {
	case groupNameColumn:
		names = make([]string, len(groups))
		for i := range groups {
			names[i] = strings.ToLower(displayGroupLabel(groups[i], by, m))
		}
	case groupInputColumn:
		inputs = make([]bigint.BigUint, len(groups))
		for i := range groups {
			t := groups[i].Tokens
			inputs[i] = totalInput(t.Input, t.CacheWrite, t.CacheRead)
		}
	}
	slices.SortStableFunc(s.order, func(i, j int) int {
		a, b := &groups[i], &groups[j]
		var result int
		switch s.column {
		case groupNameColumn:
			result = strings.Compare(names[i], names[j])
		case groupInputColumn:
			result = inputs[i].Cmp(inputs[j])
		case groupOutputColumn:
			result = a.Tokens.Output.Cmp(b.Tokens.Output)
		case groupWriteColumn:
			result = a.Tokens.CacheWrite.Cmp(b.Tokens.CacheWrite)
		case groupReadColumn:
			result = a.Tokens.CacheRead.Cmp(b.Tokens.CacheRead)
		case groupRequestsColumn:
			result = cmp.Compare(a.Requests, b.Requests)
		case groupCostColumn:
			x, y := groupAmount(a), groupAmount(b)
			// Unknown amounts stay after zero in either direction.
			if x == nil || y == nil {
				if x == y {
					return 0
				}
				if x == nil {
					return 1
				}
				return -1
			}
			result = x.Cmp(*y)
		}
		if s.descending {
			return -result
		}
		return result
	})
	return s.order
}
