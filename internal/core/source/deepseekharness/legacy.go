package deepseekharness

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"slices"
	"strconv"
)

type span struct{ first, last uint64 }

func appendSpan(ranges []span, s span) []span {
	if n := len(ranges); n != 0 && ranges[n-1].last+1 == s.first {
		ranges[n-1].last = s.last
		return ranges
	}
	return append(ranges, s)
}

// Keep ranges compact even for very large untrusted bounds. Two numbers at
// the top level cite two individual events, never an interval.
func decodeSources(raw jsontext.Value, seq uint64) ([]span, bool) {
	if raw == nil {
		return nil, true
	}
	var entries []jsontext.Value
	if raw.Kind() != '[' || jsonv2.Unmarshal(raw, &entries) != nil {
		return nil, false
	}
	var out []span
	var count uint64
	ranged, ordered := false, true
	for _, entry := range entries {
		var r span
		var ok bool
		if entry.Kind() == '[' {
			ranged = true
			var pair []jsontext.Value
			if jsonv2.Unmarshal(entry, &pair) != nil || len(pair) != 2 {
				return nil, false
			}
			r.first, ok = number(pair[0])
			if !ok {
				return nil, false
			}
			r.last, ok = number(pair[1])
		} else {
			r.first, ok = number(entry)
			r.last = r.first
		}
		if !ok || r.first > r.last || r.last >= seq || r.last-r.first+1 > seq-count {
			return nil, false
		}
		count += r.last - r.first + 1
		if len(out) > 0 && r.first <= out[len(out)-1].last {
			ordered = false
		}
		out = appendSpan(out, r)
	}
	return out, !ranged || ordered
}

type attemptGroup struct {
	key               coordinates
	spans             []span
	usage, ms         jsontext.Value
	invalid, terminal bool
	line              uint64
	model             string
	effort            string
}

func (g *attemptGroup) matches(refs []span) bool { return slices.Equal(g.spans, refs) }

func (p *parser) closePending() {
	g := p.pending
	if g == nil {
		return
	}
	p.pending = nil
	if g.spans[0].first < p.seedLength {
		return
	}
	id := p.slot(g.key)
	p.record(id, true, g.model, g.effort, g.ms, g.usage, !g.invalid)
	if g.usage != nil || g.invalid {
		p.candidates[p.byID[id]].event.Line = g.line
	}
}

func (p *parser) group(key coordinates, r span, ms jsontext.Value) *attemptGroup {
	if p.pending != nil && (p.pending.key != key || p.pending.terminal) {
		p.closePending()
	}
	if p.pending == nil {
		p.pending = &attemptGroup{key: key, effort: p.effort}
	} else if p.pending.spans[0].first < p.seedLength && r.first >= p.seedLength {
		return nil
	}
	g := p.pending
	g.spans = appendSpan(g.spans, r)
	g.ms = ms
	g.model = p.activeModel
	g.line = p.out.Stats.LinesSeen - 1
	return g
}

func (p *parser) chunkRow(row envelope, seq uint64) {
	var data struct {
		position
		Chunk streamChunk `json:"chunk"`
	}
	if jsonv2.Unmarshal(row.Data, &data) != nil || !data.valid() || data.Chunk.Type == "" {
		p.poison()
		return
	}
	g := p.group(data.key(), span{seq, seq}, row.Time)
	if g == nil {
		p.poison()
		return
	}
	switch data.Chunk.Type {
	case "usage":
		g.usage = data.Chunk.Usage
		g.invalid = g.usage == nil
	case "finish":
		g.terminal = true
	}
}

func packed(t string) bool {
	return t == "text-chunks" || t == "reasoning-chunks" || t == "tool-call-chunks"
}

func (p *parser) packedRow(row envelope) bool {
	seq, ok := number(row.Seq0)
	if !ok || seq != p.next {
		return false
	}
	var data struct {
		position
		Texts []string `json:"texts"`
		Args  []string `json:"args"`
		Delta []int64  `json:"dt"`
	}
	if jsonv2.Unmarshal(row.Data, &data) != nil || !data.valid() {
		return false
	}
	n := len(data.Texts)
	if row.Type == "tool-call-chunks" {
		n = len(data.Args)
	}
	if n == 0 || len(data.Delta) != n-1 {
		return false
	}
	ms, ok := number(row.Time0)
	if !ok {
		return false
	}
	for _, d := range data.Delta {
		if d < -int64(ms) || d > maxSafeInteger-int64(ms) {
			return false
		}
		ms = uint64(int64(ms) + d)
	}
	p.next += uint64(n)
	if seq < p.seedLength && p.next > p.seedLength {
		return false
	}
	return p.group(data.key(), span{seq, p.next - 1}, strconv.AppendUint(nil, ms, 10)) != nil
}
