package main

import (
	"bufio"
	"context"
	json "encoding/json/v2"
	"io"

	"github.com/ywltby/tokenscope/internal/core/model"
	ide "github.com/ywltby/tokenscope/internal/core/source/antigravityide"
)

// One in-memory, allowlisted projection per line. Never pipe raw service
// responses here. No identifiers, paths or decoder errors go to stdout.
type projection struct {
	Header     ide.Header
	Steps      []ide.Step
	Generators []ide.Generator
}

func (p *projection) Head(context.Context) (ide.Header, error) { return p.Header, nil }
func (p *projection) StepPage(_ context.Context, i int) ([]ide.Step, error) {
	return p.Steps[i:min(len(p.Steps), i+512)], nil
}
func (p *projection) GeneratorPage(_ context.Context, i int) ([]ide.Generator, error) {
	return p.Generators[i:min(len(p.Generators), i+512)], nil
}

type summary struct {
	Sessions, Steps, Generators, Groups, Responses, Main, Checkpoint, Browser, FailedAttempts int
	Tokens, Input, Output, CacheRead, CacheWrite                                              string
}

// -compare takes pairs of independently decoded sessions in adjacent lines.
// Matching totals alone would miss swaps of IDs, times or token buckets.
func verifyInput(ctx context.Context, in io.Reader, compare bool) (summary, bool) {
	var s summary
	scan := bufio.NewScanner(in)
	scan.Buffer(make([]byte, 64<<10), 64<<20)
	var all []ide.Response
	var expected map[string]ide.Response
	var head ide.Header
	for scan.Scan() {
		var p projection
		if ctx.Err() != nil || s.Sessions >= 10000 || json.Unmarshal(scan.Bytes(), &p, json.RejectUnknownMembers(true)) != nil {
			return summary{}, false
		}
		rows, err := ide.Read(ctx, p.Header.CascadeID, &p)
		if err != nil || len(all)+len(rows) > 500000 {
			return summary{}, false
		}
		if compare {
			if expected == nil {
				head, expected = p.Header, make(map[string]ide.Response, len(rows))
				for _, r := range rows {
					expected[r.ID] = r
				}
				continue
			}
			if head != p.Header || len(expected) != len(rows) {
				return summary{}, false
			}
			for _, r := range rows {
				if expected[r.ID] != r {
					return summary{}, false
				}
			}
			expected = nil
		}
		all = append(all, rows...)
		s.Sessions++
		s.Steps += p.Header.Steps
		s.Generators += p.Header.Generators
	}
	if scan.Err() != nil || s.Sessions == 0 || expected != nil || ctx.Err() != nil {
		return summary{}, false
	}
	unique, err := ide.Merge(nil, all)
	if err != nil {
		return summary{}, false
	}
	groups := map[ide.GroupKey]bool{}
	var counts model.BigTokenCounts
	for _, r := range unique {
		groups[r.Group] = true
		switch r.Group.Kind {
		case "MAIN":
			s.Main++
		case "CHECKPOINT":
			s.Checkpoint++
		case "BROWSER_SUBAGENT":
			s.Browser++
		}
		if r.AttemptFailed {
			s.FailedAttempts++
		}
		counts = counts.AddCounts(r.Counts)
	}
	s.Groups, s.Responses = len(groups), len(unique)
	s.Tokens = counts.Total().String()
	s.Input, s.Output = counts.Input.String(), counts.Output.String()
	s.CacheRead, s.CacheWrite = counts.CacheRead.String(), counts.CacheWrite.String()
	return s, true
}
