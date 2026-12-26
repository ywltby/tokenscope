package aggregate

import (
	"slices"
	"strings"
	"unsafe"

	"github.com/ywltby/tokenscope/internal/core/model"
)

// DetailPart is a contiguous run of unfinalized request groups. Labels, day
// rollups and the footer belong to the complete report, never an individual run.
type DetailPart struct {
	groups      []groupState
	unallocated model.BigTokenCounts
}

// NewDetailState shares the frozen pricing and coverage decisions only.
func (s *State) NewDetailState() *State {
	part := NewState(s.by, s.tz, s.pricing)
	part.covered = s.covered
	return part
}

// FreezeDetails is called before any rollups. Return the bytes retained
// outside the value so the owning query can decide whether to keep it.
func (s *State) FreezeDetails() (DetailPart, int) {
	p := DetailPart{unallocated: s.unallocated, groups: make([]groupState, 0, len(s.groups))}
	n := p.unallocated.HeapBytes() + cap(p.groups)*int(unsafe.Sizeof(groupState{}))
	for _, acc := range s.groups {
		g := &acc.group
		g.Key = strings.Clone(g.Key)
		acc.representative = strings.Clone(acc.representative)
		g.Agents = slices.Clone(g.Agents)
		n += len(g.Key) + len(acc.representative) + len(g.CostDetail) + len(g.UnknownReason)
		n += g.CostUSD.HeapBytes() + g.Tokens.HeapBytes() + g.UnknownTokens.HeapBytes()
		n += cap(g.Agents) * int(unsafe.Sizeof(""))
		for _, agent := range g.Agents {
			n += len(agent)
		}
		p.groups = append(p.groups, acc)
	}
	return p, n
}

// MergeDetails consumes runs in query order to preserve first-seen agents
// within each group. The raw model representative is the lexical minimum.
func (s *State) MergeDetails(p DetailPart) error {
	s.unallocated = s.unallocated.Add(p.unallocated)
	for _, part := range p.groups {
		g := part.group
		dst := s.groups[g.Key]
		dst.group.Key = g.Key
		if err := addGroup(&dst.group, g); err != nil {
			return err
		}
		dst.unknownModel = dst.unknownModel || part.unknownModel
		if part.haveRepresentative && (!dst.haveRepresentative || part.representative < dst.representative) {
			dst.representative, dst.haveRepresentative = part.representative, true
		}
		for _, agent := range g.Agents {
			if !slices.Contains(s.agents, agent) {
				s.agents = append(s.agents, agent)
			}
		}
		s.groups[g.Key] = dst
	}
	return nil
}
