// Package codebuddy reads CodeBuddy CLI request usage from local transcripts.
package codebuddy

import (
	"bufio"
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelid"
	"github.com/ywltby/tokenscope/internal/core/source"
	"github.com/ywltby/tokenscope/internal/core/source/projectpath"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

type transcriptRow struct {
	Type      string         `json:"type"`
	Role      string         `json:"role"`
	Session   string         `json:"sessionId"`
	ID        string         `json:"id"`
	CWD       string         `json:"cwd"`
	Timestamp jsontext.Value `json:"timestamp"`
	Provider  jsontext.Value `json:"providerData"`
}

type providerData struct {
	MessageID    string         `json:"messageId"`
	Step         jsontext.Value `json:"stepSeq"`
	RequestModel string         `json:"requestModelId"`
	Model        string         `json:"model"`
	Raw          jsontext.Value `json:"rawUsage"`
	Normalized   jsontext.Value `json:"usage"`
}

// readCount rejects a filled non-integer counter (including null). An
// absent counter stays zero. Parsing the original text preserves uint64s.
type readCount uint64

func (n *readCount) UnmarshalJSON(data []byte) error {
	v, err := strconv.ParseUint(string(data), 10, 64)
	if err == nil {
		*n = readCount(v)
	}
	return err
}

type cacheDetail struct {
	Cached readCount `json:"cached_tokens"`
}

type rawUsage struct {
	Prompt  readCount   `json:"prompt_tokens"`
	Output  readCount   `json:"completion_tokens"`
	Hit     readCount   `json:"prompt_cache_hit_tokens"`
	Read    readCount   `json:"cache_read_input_tokens"`
	Cached  readCount   `json:"cached_tokens"`
	Details cacheDetail `json:"prompt_tokens_details"`
	Write   readCount   `json:"prompt_cache_write_tokens"`
	Create  readCount   `json:"cache_creation_input_tokens"`
}

type normalizedUsage struct {
	Prompt  readCount      `json:"inputTokens"`
	Output  readCount      `json:"outputTokens"`
	Details []*cacheDetail `json:"inputTokensDetails"`
}

func present(raw jsontext.Value) bool { return len(raw) > 0 && raw.Kind() != 'n' }

func (p *providerData) counts() (model.TokenCounts, error) {
	var prompt uint64
	var counts model.TokenCounts
	if present(p.Raw) {
		var u rawUsage
		if err := jsonv2.Unmarshal(p.Raw, &u); err != nil {
			return counts, err
		}
		prompt = uint64(u.Prompt)
		counts.Output = uint64(u.Output)
		counts.CacheRead = uint64(max(u.Hit, u.Read, u.Cached, u.Details.Cached))
		counts.CacheWrite = uint64(max(u.Write, u.Create))
	} else {
		var u normalizedUsage
		if err := jsonv2.Unmarshal(p.Normalized, &u); err != nil {
			return counts, err
		}
		prompt = uint64(u.Prompt)
		counts.Output = uint64(u.Output)
		for _, d := range u.Details {
			if d == nil {
				return counts, errors.New("missing cache detail object")
			}
			sum, err := model.CheckedAddU64(counts.CacheRead, uint64(d.Cached))
			if err != nil {
				return counts, err
			}
			counts.CacheRead = sum
		}
	}
	cached, err := model.CheckedAddU64(counts.CacheRead, counts.CacheWrite)
	if err != nil || cached > prompt {
		return counts, errors.New("cached tokens exceed prompt")
	}
	counts.Input = prompt - cached
	return counts, nil
}

func (p *providerData) recordID(id string) string {
	if strings.TrimSpace(p.MessageID) != "" {
		if step, err := strconv.ParseInt(string(p.Step), 10, 64); err == nil {
			raw, _ := json.Marshal([3]any{"step", p.MessageID, step})
			return string(raw)
		}
	}
	if strings.TrimSpace(id) == "" {
		return ""
	}
	raw, _ := json.Marshal([2]string{"record", id})
	return string(raw)
}

type projectContext struct {
	initial string
	tracker projectpath.ProjectRootTracker
}

type parser struct {
	result         source.FileParse
	path, fallback string
	sessions       map[string]*projectContext
}

// Replay files where a placeholder could have displaced a valid step.
const ParseRevision = "codebuddy-v4"

// Parse processes complete physical lines. The writer may still be appending
// the final JSON value, even when it happens to parse before its newline.
func Parse(r io.Reader, path, projectsRoot string) (source.FileParse, error) {
	fallback := model.UnknownProject
	if rel, err := filepath.Rel(projectsRoot, path); err == nil && filepath.IsLocal(rel) {
		if slug, _, ok := strings.Cut(rel, string(filepath.Separator)); ok {
			fallback = "codebuddy-cli:" + slug
		}
	}
	p := parser{path: path, fallback: fallback, sessions: make(map[string]*projectContext)}
	reader := bufio.NewReader(r)
	for lineNo := uint64(0); ; lineNo++ {
		line, err := reader.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			p.result.PendingTail = len(bytes.TrimSpace(line)) != 0
			break
		}
		if err != nil {
			return source.FileParse{Stats: source.CollectStats{IOErrors: 1}}, err
		}
		if len(bytes.TrimSpace(line)) != 0 {
			p.result.Stats.LinesSeen++
			p.ingest(line, lineNo)
		}
	}
	p.result.Stats.Events = uint64(len(p.result.Events))
	return p.result, nil
}

func rowTime(raw jsontext.Value) (time.Time, error) {
	ms, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil {
		return time.Time{}, err
	}
	if ms >= 0 {
		return timeutil.TimestampFromUnixMillis(uint64(ms))
	}
	// The shared unsigned helper covers ordinary epoch times. Apply the same
	// supported civil range to signed, pre-epoch millisecond observations.
	return timeutil.ParseTimestamp(timeutil.FormatTimestampUTC(time.UnixMilli(ms)))
}

func (p *parser) ingest(line []byte, lineNo uint64) {
	var row transcriptRow
	if jsontext.Value(line).Kind() != '{' || jsonv2.Unmarshal(line, &row) != nil {
		p.result.Stats.BadLines++
		return
	}
	ctx := p.sessions[row.Session]
	if cwd, ok := projectpath.Normalize(row.CWD); ok && strings.TrimSpace(row.Session) != "" {
		if ctx == nil {
			ctx = &projectContext{initial: cwd}
			p.sessions[row.Session] = ctx
		}
		ctx.tracker.Observe(cwd)
	}
	if !(row.Type == "function_call" || (row.Type == "message" && row.Role == "assistant")) || !present(row.Provider) {
		return
	}
	var provider providerData
	if err := jsonv2.Unmarshal(row.Provider, &provider); err != nil {
		p.result.Stats.BadLines++
		return
	}
	if !present(provider.Raw) && !present(provider.Normalized) {
		return
	}
	counts, err := provider.counts()
	if err != nil {
		p.result.Stats.BadLines++
		return
	}
	if counts == (model.TokenCounts{}) {
		p.result.Stats.SkippedZeroUsage++
		return
	}
	id := provider.recordID(row.ID)
	ts, err := rowTime(row.Timestamp)
	if strings.TrimSpace(row.Session) == "" || id == "" || err != nil {
		p.result.Stats.BadLines++
		return
	}
	modelID := strings.TrimSpace(provider.RequestModel)
	if strings.TrimSpace(modelid.IdentityKey(modelID)) == "" {
		modelID = strings.TrimSpace(provider.Model)
	}
	if strings.TrimSpace(modelid.IdentityKey(modelID)) == "" {
		modelID = model.UnknownModel
	}
	e := model.UsageEvent{Agent: model.CodeBuddyCLI, TS: ts, Model: modelID, SessionID: row.Session, RecordID: id,
		Project: p.fallback, SourcePath: p.path, Line: lineNo, InputTokens: counts.Input, OutputTokens: counts.Output,
		CacheReadTokens: counts.CacheRead, CacheWriteTokens: counts.CacheWrite}
	if err := e.ValidateBuckets(); err != nil {
		p.result.Stats.BadLines++
		return
	}
	if ctx != nil {
		e.Project, _ = ctx.tracker.Root()
		cwd, _ := ctx.tracker.CWD()
		e.EventCWD = &cwd
		e.SessionInitialCWD = &ctx.initial
	}
	p.result.Events = append(p.result.Events, e)
}
