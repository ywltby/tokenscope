// Package antigravityide validates a minimal projection of an IDE 1.16.5
// trajectory. The projection is not the wire format of a .pb file.
package antigravityide

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
)

const Version = model.AntigravityIDEVersion

// Bound both projected rows and page requests, including single-item pages.
const (
	maxRows     = 100000
	maxAttempts = 200000
	maxPages    = 10000
)

var (
	errIncomplete = errors.New("incomplete IDE trajectory")
	errLimit      = errors.New("IDE read limit exceeded")
	errConflict   = errors.New("conflicting IDE usage")
	errUsage      = errors.New("invalid IDE usage")
)

// Pages is bound to one frozen conversation. Pages must not retain message
// text. Header totals refer to the complete trajectory, not the embedded page.
type Pages interface {
	Head(context.Context) (Header, error)
	StepPage(context.Context, int) ([]Step, error)
	GeneratorPage(context.Context, int) ([]Generator, error)
}
type Header struct {
	Version, CascadeID, TrajectoryID string
	Steps, Generators                int
	Project                          string
}
type Source struct {
	CascadeID, TrajectoryID string
	Step, Generator         int
}
type Step struct {
	Index  int
	Kind   string
	Source *Source
	GroupUsage
}
type Generator struct {
	Index       int
	StepIndices []int
	GroupUsage
}
type GroupUsage struct {
	CreatedAt  string
	Usage      *Usage
	RetryInfos []Attempt
	Failed     bool
}
type GroupKey struct {
	CascadeID, TrajectoryID, Kind string
	Index                         int
}

func validID(id string) bool {
	return len(id) > 0 && len(id) <= 512 && strings.TrimSpace(id) == id && !strings.ContainsAny(id, "\r\n\x00")
}

// Read returns no rows if a page or either direction of a reference fails.
// Never add the partial list sometimes embedded in the head response.
func Read(ctx context.Context, cascade string, p Pages) ([]Response, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	h, err := p.Head(ctx)
	if err != nil {
		return nil, err
	}
	if h.Version != Version || h.CascadeID != cascade || !validID(cascade) || !validID(h.TrajectoryID) || h.Steps < 0 || h.Generators < 0 {
		return nil, errIncomplete
	}
	if h.Steps > maxRows || h.Generators > maxRows {
		return nil, errLimit
	}
	type reference struct {
		generator int
		kind      string
	}
	refs := make(map[int]reference)
	var steps, main []Response
	budget := maxAttempts
	group := func(kind string, i int) GroupKey { return GroupKey{h.CascadeID, h.TrajectoryID, kind, i} }
	err = pages(ctx, h.Steps, p.StepPage, func(i int, s Step) error {
		if s.Index != i {
			return errIncomplete
		}
		if r := s.Source; r != nil {
			if r.Step != i || r.CascadeID != cascade || r.TrajectoryID != h.TrajectoryID || r.Generator < 0 || r.Generator >= h.Generators {
				return errIncomplete
			}
			refs[i] = reference{r.Generator, s.Kind}
		} else if s.Kind == "PLANNER_RESPONSE" {
			return errIncomplete
		}
		if s.Kind == "CHECKPOINT" || s.Kind == "BROWSER_SUBAGENT" {
			rows, err := expand(group(s.Kind, i), s.GroupUsage, &budget)
			if err != nil {
				return err
			}
			steps = append(steps, rows...)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = pages(ctx, h.Generators, p.GeneratorPage, func(i int, g Generator) error {
		if i != g.Index || len(g.StepIndices) > len(refs) {
			return errIncomplete
		}
		for _, index := range g.StepIndices {
			if owner, ok := refs[index]; !ok || owner.generator != i {
				return errIncomplete
			}
			delete(refs, index)
		}
		rows, err := expand(group("MAIN", i), g.GroupUsage, &budget)
		if err != nil {
			return err
		}
		main = append(main, rows...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	// In 1.16.5 these steps can carry generation context without being
	// generated outputs. Every listed step still needs an exact backlink.
	for _, r := range refs {
		switch r.kind {
		case "EPHEMERAL_MESSAGE", "USER_INPUT", "CHECKPOINT", "ERROR_MESSAGE",
			"CODE_ACTION", "CODE_ACKNOWLEDGEMENT", "CONVERSATION_HISTORY", "KNOWLEDGE_ARTIFACTS":
		default:
			return nil, errIncomplete
		}
	}
	end, err := p.Head(ctx)
	if err != nil {
		return nil, err
	}
	if end != h {
		return nil, errIncomplete
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	return Merge(nil, append(main, steps...))
}

func pages[T any](ctx context.Context, total int, read func(context.Context, int) ([]T, error), accept func(int, T) error) error {
	offset := 0
	for page := 0; page < maxPages; page++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		rows, err := read(ctx, offset)
		if err != nil {
			return err
		}
		if len(rows) > total-offset || len(rows) == 0 && offset < total {
			return errIncomplete
		}
		if offset == total {
			return nil
		}
		for i, row := range rows {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := accept(offset+i, row); err != nil {
				return err
			}
		}
		offset += len(rows)
	}
	return errLimit
}
