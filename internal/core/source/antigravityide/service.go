package antigravityide

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"io"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/source/projectpath"
)

// ServicePages projects Connect JSON from one independently verified 1.16.5
// worker. Call owns endpoint authentication, cancellation and HTTP status
// checks. This package neither starts a process nor discovers an endpoint.
type ServicePages struct {
	Version, CascadeID string
	Call               func(context.Context, string, []byte) (io.ReadCloser, error)
}

const maxPageBytes = 32 << 20

func (p ServicePages) page(ctx context.Context, method string, request, result any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.Version != Version || p.Call == nil || sessionName(p.CascadeID+".pb") == "" {
		return errIncomplete
	}
	data, err := json.Marshal(request)
	if err != nil {
		return errIncomplete
	}
	body, err := p.Call(ctx, method, data)
	if err != nil || body == nil {
		if body != nil {
			_ = body.Close()
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errIncomplete
	}
	b, err := io.ReadAll(io.LimitReader(body, maxPageBytes+1))
	closed := body.Close()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if len(b) > maxPageBytes {
		return errLimit
	}
	if err != nil || closed != nil || !bytes.HasPrefix(bytes.TrimSpace(b), []byte("{")) {
		return errIncomplete
	}
	if err := json.Unmarshal(b, result); err != nil {
		if errors.Is(err, errLimit) {
			return errLimit
		}
		return errIncomplete
	}
	return ctx.Err()
}

// Check bounds during decoding. Even a small page can contain millions
// of empty objects. A missing repeated field means zero items, null does not.
type serviceList[T any] []T

func (a *serviceList[T]) UnmarshalJSONFrom(d *jsontext.Decoder) error {
	if t, err := d.ReadToken(); err != nil || t.Kind() != '[' {
		return errIncomplete
	}
	for d.PeekKind() != ']' {
		if len(*a) >= maxRows {
			return errLimit
		}
		if d.PeekKind() == 'n' {
			return errIncomplete
		}
		var item T
		if err := json.UnmarshalDecode(d, &item); err != nil {
			return err
		}
		*a = append(*a, item)
	}
	_, err := d.ReadToken()
	return err
}

func (p ServicePages) Head(ctx context.Context) (Header, error) {
	var r struct {
		Trajectory struct {
			CascadeID    string `json:"cascadeId"`
			TrajectoryID string `json:"trajectoryId"`
			Metadata     struct {
				Workspaces serviceList[struct {
					URI string `json:"workspaceFolderAbsoluteUri"`
				}] `json:"workspaces"`
			} `json:"metadata"`
		} `json:"trajectory"`
		Steps      int `json:"numTotalSteps"`
		Generators int `json:"numTotalGeneratorMetadata"`
	}
	req := struct {
		ID string `json:"cascadeId"`
	}{p.CascadeID}
	if err := p.page(ctx, "GetCascadeTrajectory", req, &r); err != nil {
		return Header{}, err
	}
	h := Header{
		Version: p.Version, CascadeID: r.Trajectory.CascadeID, TrajectoryID: r.Trajectory.TrajectoryID,
		Steps: r.Steps, Generators: r.Generators,
	}
	if ws := r.Trajectory.Metadata.Workspaces; len(ws) == 1 {
		h.Project, _ = projectpath.Normalize(ws[0].URI)
	}
	return h, nil
}

type outputPart struct {
	Counter
	present bool
}

func (v *outputPart) UnmarshalJSON(b []byte) error {
	v.present = true
	return v.Counter.UnmarshalJSON(b)
}

type serviceUsage struct {
	Model      string     `json:"model"`
	ResponseID string     `json:"responseId"`
	Input      Counter    `json:"inputTokens"`
	Output     Counter    `json:"outputTokens"`
	Read       Counter    `json:"cacheReadTokens"`
	Write      Counter    `json:"cacheWriteTokens"`
	Thinking   outputPart `json:"thinkingOutputTokens"`
	Response   outputPart `json:"responseOutputTokens"`
}

func (s *serviceUsage) usage() *Usage {
	if s == nil {
		return nil
	}
	u := &Usage{
		ResponseID: s.ResponseID, InputTokens: s.Input, OutputTokens: s.Output,
		CacheReadTokens: s.Read, CacheWriteTokens: s.Write,
		ThinkingOutputTokens: s.Thinking.Counter, ResponseOutputTokens: s.Response.Counter,
		thinking: s.Thinking.present, response: s.Response.present,
	}
	// Only model names confirmed on responses are mapped.
	switch s.Model {
	case "MODEL_GOOGLE_GEMINI_2_5_FLASH":
		u.Model = "gemini-2.5-flash"
	case "MODEL_GOOGLE_GEMINI_2_5_FLASH_LITE":
		u.Model = "gemini-2.5-flash-lite"
	}
	return u
}

type serviceRetry struct {
	Usage *serviceUsage `json:"usage"`
	Error string        `json:"error"`
}

func groupUsage(stamp string, total *serviceUsage, retries []serviceRetry, failed bool) GroupUsage {
	g := GroupUsage{CreatedAt: stamp, Usage: total.usage(), Failed: failed}
	for _, r := range retries {
		g.RetryInfos = append(g.RetryInfos, Attempt{Usage: r.Usage.usage(), Failed: r.Error != ""})
	}
	return g
}

func (p ServicePages) StepPage(ctx context.Context, offset int) ([]Step, error) {
	req := struct {
		ID     string `json:"cascadeId"`
		Offset int    `json:"stepOffset"`
	}{p.CascadeID, offset}
	var r struct {
		Steps serviceList[struct {
			Kind     string `json:"type"`
			Status   string `json:"status"`
			Metadata struct {
				CreatedAt string                    `json:"createdAt"`
				Usage     *serviceUsage             `json:"modelUsage"`
				Retries   serviceList[serviceRetry] `json:"retryInfos"`
				Source    *struct {
					CascadeID    string `json:"cascadeId"`
					TrajectoryID string `json:"trajectoryId"`
					Step         int    `json:"stepIndex"`
					Generator    int    `json:"metadataIndex"`
				} `json:"sourceTrajectoryStepInfo"`
			} `json:"metadata"`
		}] `json:"steps"`
	}
	if err := p.page(ctx, "GetCascadeTrajectorySteps", req, &r); err != nil {
		return nil, err
	}
	rows := make([]Step, len(r.Steps))
	for i, s := range r.Steps {
		kind, ok := strings.CutPrefix(s.Kind, "CORTEX_STEP_TYPE_")
		if !ok || kind == "" {
			return nil, errIncomplete
		}
		v := Step{Index: offset + i, Kind: kind}
		m := s.Metadata
		if src := m.Source; src != nil {
			v.Source = &Source{src.CascadeID, src.TrajectoryID, src.Step, src.Generator}
		}
		if v.Kind == "CHECKPOINT" || v.Kind == "BROWSER_SUBAGENT" {
			v.GroupUsage = groupUsage(m.CreatedAt, m.Usage, m.Retries, s.Status != "CORTEX_STEP_STATUS_DONE")
		}
		rows[i] = v
	}
	return rows, nil
}

func (p ServicePages) GeneratorPage(ctx context.Context, offset int) ([]Generator, error) {
	req := struct {
		ID       string `json:"cascadeId"`
		Offset   int    `json:"generatorMetadataOffset"`
		Messages bool   `json:"includeMessages"`
	}{p.CascadeID, offset, false}
	var r struct {
		Generators serviceList[struct {
			Steps serviceList[int] `json:"stepIndices"`
			Error string           `json:"error"`
			Chat  struct {
				Start struct {
					CreatedAt string `json:"createdAt"`
				} `json:"chatStartMetadata"`
				Usage   *serviceUsage             `json:"usage"`
				Retries serviceList[serviceRetry] `json:"retryInfos"`
			} `json:"chatModel"`
		}] `json:"generatorMetadata"`
	}
	if err := p.page(ctx, "GetCascadeTrajectoryGeneratorMetadata", req, &r); err != nil {
		return nil, err
	}
	rows := make([]Generator, len(r.Generators))
	for i, g := range r.Generators {
		rows[i] = Generator{
			Index: offset + i, StepIndices: g.Steps,
			GroupUsage: groupUsage(g.Chat.Start.CreatedAt, g.Chat.Usage, g.Chat.Retries, g.Error != ""),
		}
	}
	return rows, nil
}
