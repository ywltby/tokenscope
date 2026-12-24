package antigravityide

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
)

// Counter accepts the decimal string representation of uint64. Only an
// absent scalar defaults to zero. No floating point round trip is allowed.
type Counter uint64

func (c *Counter) UnmarshalJSON(b []byte) error {
	if len(b) < 3 || b[0] != '"' || b[len(b)-1] != '"' {
		return errUsage
	}
	v, err := strconv.ParseUint(string(b[1:len(b)-1]), 10, 64)
	if err != nil {
		return errUsage
	}
	*c = Counter(v)
	return nil
}

type Usage struct {
	ResponseID, Model                                            string
	modelID, apiProvider                                         uint64
	InputTokens, OutputTokens, CacheReadTokens, CacheWriteTokens Counter
	ThinkingOutputTokens, ResponseOutputTokens                   Counter
	thinking, response                                           bool
}
type Attempt struct {
	Usage  *Usage
	Failed bool
}

// Do not accept encoding/json's last-value-wins rule for evidence.
func (u *Usage) UnmarshalJSON(b []byte) error {
	d := json.NewDecoder(bytes.NewReader(b))
	if start, err := d.Token(); err != nil || start != json.Delim('{') {
		return errUsage
	}
	var v Usage
	seen := map[string]bool{}
	for d.More() {
		key, err := d.Token()
		k, ok := key.(string)
		if !ok || err != nil {
			return errUsage
		}
		k = strings.ToLower(k)
		if seen[k] {
			return errUsage
		}
		seen[k] = true
		var target any
		switch k {
		case "responseid":
			target = &v.ResponseID
		case "model":
			target = &v.Model
		case "inputtokens":
			target = &v.InputTokens
		case "outputtokens":
			target = &v.OutputTokens
		case "cachereadtokens":
			target = &v.CacheReadTokens
		case "cachewritetokens":
			target = &v.CacheWriteTokens
		case "thinkingoutputtokens":
			target = &v.ThinkingOutputTokens
			v.thinking = true
		case "responseoutputtokens":
			target = &v.ResponseOutputTokens
			v.response = true
		default:
			return errUsage
		}
		if d.Decode(target) != nil {
			return errUsage
		}
	}
	if _, err := d.Token(); err != nil {
		return errUsage
	}
	*u = v
	return nil
}

type Response struct {
	ID, Model                            string
	CreatedAt                            time.Time
	Counts                               model.TokenCounts
	Group                                GroupKey
	Detailed, GroupFailed, AttemptFailed bool
}

func (u *Usage) counts() (model.TokenCounts, error) {
	if u == nil {
		return model.TokenCounts{}, nil
	}
	e := model.UsageEvent{InputTokens: uint64(u.InputTokens), OutputTokens: uint64(u.OutputTokens), CacheReadTokens: uint64(u.CacheReadTokens), CacheWriteTokens: uint64(u.CacheWriteTokens)}
	if e.ValidateBuckets() != nil {
		return model.TokenCounts{}, errUsage
	}
	parts, err := model.CheckedAddU64(uint64(u.ThinkingOutputTokens), uint64(u.ResponseOutputTokens))
	if err != nil || parts > e.OutputTokens || u.thinking && u.response && parts != e.OutputTokens {
		return model.TokenCounts{}, errUsage
	}
	return e.TokenCounts(), nil
}
func expand(group GroupKey, g GroupUsage, budget *int) ([]Response, error) {
	if len(g.RetryInfos) >= *budget {
		return nil, errLimit
	}
	*budget -= len(g.RetryInfos) + 1
	total, err := g.Usage.counts()
	if err != nil {
		return nil, err
	}
	stamp, stampErr := time.Parse(time.RFC3339Nano, g.CreatedAt)
	var rows []Response
	add := func(u *Usage, c model.TokenCounts, detail, failed bool) error {
		if stampErr != nil || stamp.IsZero() || !validID(u.ResponseID) {
			return errUsage
		}
		name := u.Model
		// Only verified names belong in Model. Never infer a model from the
		// planner setting, a numeric placeholder or a neighbouring response.
		if strings.HasPrefix(name, "MODEL_") || !validID(name) {
			name = ""
		}
		rows = append(rows, Response{ID: u.ResponseID, Model: name, CreatedAt: stamp.UTC(), Counts: c, Group: group, Detailed: detail, GroupFailed: g.Failed, AttemptFailed: failed})
		return nil
	}
	var sum model.TokenCounts
	var thinking, response uint64
	allThinking, allResponse := true, true
	seen := map[string]Attempt{}
	for _, a := range g.RetryInfos {
		u := a.Usage
		c, err := u.counts()
		if err != nil {
			return nil, err
		}
		if c == (model.TokenCounts{}) {
			continue
		}
		if prev, ok := seen[u.ResponseID]; ok {
			if *prev.Usage != *u || prev.Failed != a.Failed {
				return nil, errConflict
			}
			continue
		}
		if err = add(u, c, true, a.Failed); err != nil {
			return nil, err
		}
		seen[u.ResponseID] = a
		if sum, err = sum.CheckedAdd(c); err != nil {
			return nil, errUsage
		}
		allThinking = allThinking && u.thinking
		allResponse = allResponse && u.response
		thinking += uint64(u.ThinkingOutputTokens)
		response += uint64(u.ResponseOutputTokens)
	}
	if len(rows) > 0 {
		if sum != total || g.Usage == nil || allThinking && g.Usage.thinking && thinking != uint64(g.Usage.ThinkingOutputTokens) || allResponse && g.Usage.response && response != uint64(g.Usage.ResponseOutputTokens) {
			return nil, errConflict
		}
	} else if total != (model.TokenCounts{}) {
		if err = add(g.Usage, total, false, false); err != nil {
			return nil, err
		}
	}
	return rows, nil
}

// Merge checks prior evidence before producing a union by response ID.
// A changed group cannot silently replace one summary with multiple attempts,
// even when all their IDs differ from the original.
func Merge(prior, current []Response) ([]Response, error) {
	seen := map[string]Response{}
	// An empty summary ID means this group supplied attempts.
	levels := map[GroupKey]string{}
	var result []Response
	for _, batch := range [][]Response{prior, current} {
		for _, row := range batch {
			summaryID := ""
			if !row.Detailed {
				summaryID = row.ID
			}
			if previous, ok := levels[row.Group]; ok && previous != summaryID {
				return nil, errConflict
			}
			levels[row.Group] = summaryID
			if prev, ok := seen[row.ID]; ok {
				if prev.Counts != row.Counts || prev.CreatedAt != row.CreatedAt || prev.Model != row.Model || prev.AttemptFailed != row.AttemptFailed || prev.GroupFailed != row.GroupFailed {
					return nil, errConflict
				}
				continue
			}
			seen[row.ID] = row
			result = append(result, row)
		}
	}
	return result, nil
}
