package deepseekharness

import (
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelid"
	"github.com/ywltby/tokenscope/internal/core/source"
	"github.com/ywltby/tokenscope/internal/core/source/projectpath"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

const ParseRevision = "dsh-settings-v2"
const maxSafeInteger = 1<<53 - 1

type envelope struct {
	Type    string         `json:"type"`
	Seq     jsontext.Value `json:"seq"`
	Seq0    jsontext.Value `json:"seq0"`
	Time    jsontext.Value `json:"time"`
	Time0   jsontext.Value `json:"time0"`
	Sources jsontext.Value `json:"sourceEventSeqs"`
	Data    jsontext.Value `json:"data"`
}

type coordinates struct{ Turn, Step uint64 }

type position struct {
	Turn *uint64 `json:"turn"`
	Step *uint64 `json:"step"`
}

func (pos position) valid() bool {
	return pos.Turn != nil && pos.Step != nil && *pos.Turn <= maxSafeInteger && *pos.Step <= maxSafeInteger
}
func (pos position) key() coordinates { return coordinates{*pos.Turn, *pos.Step} }

type sample struct {
	event   model.UsageEvent
	damaged bool
	closed  bool
}

type parser struct {
	path                                   string
	out                                    source.FileParse
	session, project, activeModel, compact string
	effort                                 string
	version, seedLength, next              uint64
	seeded, marker, poisoned               bool
	pending                                *attemptGroup
	retries                                map[coordinates]uint64
	byID                                   map[string]int
	candidates                             []sample
}

// Parse reads the caller's descriptor at offset zero without reopening it.
func Parse(file *os.File, path string) (source.FileParse, error) {
	p := parser{path: path, project: model.UnknownProject}
	p.reset()
	err := p.read(file)
	if err == nil {
		err = p.finish()
	}
	if err != nil {
		stats := p.out.Stats
		stats.IOErrors = 1
		return source.FileParse{Stats: stats}, fmt.Errorf("DeepSeek Harness 会话读取失败: %w", err)
	}
	return p.out, nil
}

// Each inherited marker invalidates every earlier candidate. Keep the model
// context inherited from the prefix even across nested forks.
func (p *parser) reset() {
	p.effort = ""
	p.byID = make(map[string]int)
	p.retries = make(map[coordinates]uint64)
	p.candidates = nil
	p.compact = ""
	p.pending = nil
}

func number(v jsontext.Value) (uint64, bool) {
	n, err := strconv.ParseUint(string(v), 10, 53)
	return n, err == nil
}

func (p *parser) header(raw []byte) error {
	var h struct {
		Type       string         `json:"type"`
		ID         string         `json:"id"`
		Version    jsontext.Value `json:"version"`
		CWD        string         `json:"cwd"`
		SeedLength jsontext.Value `json:"seedLength"`
		Seeded     *bool          `json:"isSeeded"`
	}
	if jsonv2.Unmarshal(raw, &h) != nil || h.Type != "session" || strings.TrimSpace(h.ID) == "" {
		return errors.New("无效会话头")
	}
	version, ok := number(h.Version)
	if !ok || version > 4 {
		return errors.New("不支持的会话版本")
	}
	p.session, p.version = h.ID, version
	if version >= 2 {
		if h.Seeded == nil {
			return errors.New("缺少 isSeeded")
		}
		p.seeded = *h.Seeded
	} else if h.SeedLength != nil {
		p.seedLength, ok = number(h.SeedLength)
		if !ok {
			return errors.New("无效 seedLength")
		}
	}
	if cwd, ok := projectpath.Normalize(h.CWD); ok {
		p.project = cwd
	}
	return nil
}

func (p *parser) poison() {
	p.out.Stats.BadLines++
	p.out.PendingTail = true
	p.poisoned = true
	p.pending = nil
}

func (p *parser) line(raw []byte) error {
	p.out.Stats.LinesSeen++
	if len(raw) == 0 {
		return nil
	}
	if p.session == "" {
		return p.header(raw)
	}
	var row envelope
	if jsonv2.Unmarshal(raw, &row) != nil || strings.TrimSpace(row.Type) == "" {
		p.poison()
		return nil
	}
	if p.poisoned {
		return nil
	}
	if p.version < 2 && packed(row.Type) {
		if !p.packedRow(row) {
			p.poison()
		}
		return nil
	}
	seq, ok := number(row.Seq)
	if !ok || seq != p.next {
		p.poison()
		return nil
	}
	p.next++
	if row.Type == "request/header" || row.Type == "request/context" {
		p.context(row)
		if seq < p.seedLength {
			p.effort = ""
		}
		return nil
	}
	if p.version < 2 {
		switch row.Type {
		case "turn/end", "step/end", "llm/retry", "llm/retry-started", "session/end-seed":
			p.closePending()
		case "assistant/chunk":
			p.chunkRow(row, seq)
			return nil
		}
		// Track the inherited attempt up to its closing message or boundary.
		// A continuation past seedLength would mix two sessions.
		if seq < p.seedLength {
			if row.Type == "assistant/message" {
				p.pending = nil
			}
			return nil
		}
	}
	switch row.Type {
	case "session/end-seed":
		p.compact = ""
		if p.version < 2 {
			return nil
		}
		var data struct {
			Inherited jsontext.Value `json:"inherited"`
		}
		if row.Data.Kind() != '{' || jsonv2.Unmarshal(row.Data, &data) != nil {
			p.poison()
			return nil
		}
		switch string(data.Inherited) {
		case "true":
			if !p.seeded {
				return errors.New("无继承标志的会话包含继承切点")
			}
			p.marker = true
			p.reset()
		case "", "false":
		default:
			p.poison()
		}
	case "llm/retry-started":
		var pos position
		if jsonv2.Unmarshal(row.Data, &pos) != nil || !pos.valid() {
			p.poison()
			return nil
		}
		if i, ok := p.byID[p.slot(pos.key())]; ok {
			p.candidates[i].closed = true
		}
		p.retries[pos.key()]++
	case "assistant/attempt", "assistant/message":
		p.assistant(row, seq)
	case "compaction/start", "compact/start", "compaction/summary", "compact/summary", "compaction/end", "compact/end":
		p.compaction(row, seq)
	}
	return nil
}

func (p *parser) finish() error {
	if p.session == "" && !p.out.PendingTail {
		return errors.New("未找到会话头")
	}
	if p.seeded {
		if p.out.PendingTail {
			return nil
		}
		if !p.marker {
			return errors.New("继承会话缺少最后一个继承切点")
		}
	}
	if p.next < p.seedLength && !p.out.PendingTail {
		return errors.New("seedLength 超出逻辑事件数")
	}
	if !p.poisoned {
		p.closePending()
	}
	for _, s := range p.candidates {
		if p.poisoned && !s.closed {
			continue
		}
		if s.damaged {
			p.out.DSHDamaged = true
			continue
		}
		e := s.event
		if e.InputTokens|e.OutputTokens|e.CacheReadTokens|e.CacheWriteTokens == 0 {
			p.out.Stats.SkippedZeroUsage++
			if !p.poisoned {
				p.out.DSHZeros = append(p.out.DSHZeros, e)
			}
			continue
		}
		e.DSHAddOnly = p.poisoned
		p.out.Events = append(p.out.Events, e)
	}
	p.out.Stats.Events = uint64(len(p.out.Events))
	return nil
}

func (p *parser) context(row envelope) {
	if row.Type == "request/header" {
		// A new complete header supersedes the previous effort even when absent.
		p.effort = ""
	}
	var data struct {
		Model  string `json:"model"`
		Header struct {
			Config struct {
				Model  string         `json:"model"`
				Effort jsontext.Value `json:"reasoningEffort"`
			} `json:"config"`
		} `json:"header"`
	}
	if jsonv2.Unmarshal(row.Data, &data) != nil {
		return
	}
	name := data.Model
	if row.Type == "request/header" {
		name = data.Header.Config.Model
		var level string
		if raw := data.Header.Config.Effort; raw.Kind() == '"' && jsonv2.Unmarshal(raw, &level) == nil {
			p.effort = model.EffortIdentifier(level)
		}
	}
	if strings.TrimSpace(modelid.IdentityKey(name)) != "" {
		p.activeModel = name
	}
}

type streamChunk struct {
	Type  string         `json:"type"`
	Usage jsontext.Value `json:"usage"`
}

func streamUsage(raw jsontext.Value) (jsontext.Value, bool) {
	if raw == nil {
		return nil, true
	}
	var stream []struct {
		Chunk streamChunk `json:"chunk"`
	}
	if raw.Kind() != '[' || jsonv2.Unmarshal(raw, &stream) != nil {
		return nil, false
	}
	for i := len(stream) - 1; i >= 0; i-- {
		if chunk := stream[i].Chunk; chunk.Type == "usage" {
			return chunk.Usage, chunk.Usage != nil
		}
	}
	return nil, true
}

func (p *parser) assistant(row envelope, seq uint64) {
	var data struct {
		position
		Usage   jsontext.Value `json:"usage"`
		Stream  jsontext.Value `json:"stream"`
		Message struct {
			Source struct {
				Model string `json:"model"`
			} `json:"source"`
		} `json:"message"`
		Provenance struct {
			Model string `json:"model"`
		} `json:"provenance"`
	}
	if jsonv2.Unmarshal(row.Data, &data) != nil || !data.valid() {
		p.poison()
		return
	}
	key := data.key()
	attempt := row.Type == "assistant/attempt"
	effort := p.effort
	var usage jsontext.Value
	var name string
	spans, valid := decodeSources(row.Sources, seq)
	if !attempt {
		usage = data.Usage
		name = data.Message.Source.Model
		if strings.TrimSpace(modelid.IdentityKey(name)) == "" {
			name = data.Provenance.Model
		}
		if p.version < 2 && p.pending != nil {
			g := p.pending
			switch {
			case !valid:
				p.poison()
				return
			case g.key != key || row.Sources != nil && len(spans) == 0:
				p.closePending()
			case g.spans[0].first < p.seedLength || !g.matches(spans):
				// Missing or incomplete references cannot settle a pending
				// attempt, even when the message supplies its own usage.
				p.poison()
				return
			default:
				effort = g.effort
				if usage == nil {
					usage = g.usage
					valid = !g.invalid
				}
				p.pending = nil
			}
		}
	}
	if usage == nil && valid {
		usage, valid = streamUsage(data.Stream)
	}
	p.record(p.slot(key), attempt, name, effort, row.Time, usage, valid)
}

func (p *parser) slot(key coordinates) string {
	return fmt.Sprintf(`["slot",%d,%d,%d]`, key.Turn, key.Step, p.retries[key])
}

func (p *parser) compaction(row envelope, seq uint64) {
	if strings.HasSuffix(row.Type, "/end") {
		p.compact = ""
		return
	}
	var data struct {
		ID    jsontext.Value `json:"compactionId"`
		Usage jsontext.Value `json:"usage"`
		Model string         `json:"model"`
	}
	if row.Data.Kind() != '{' || jsonv2.Unmarshal(row.Data, &data) != nil {
		p.poison()
		return
	}
	var id string
	if data.ID != nil && (jsonv2.Unmarshal(data.ID, &id) != nil || strings.TrimSpace(id) == "") {
		p.poison()
		return
	}
	if strings.HasSuffix(row.Type, "/start") {
		if id == "" {
			if p.version != 0 {
				p.poison()
				return
			}
			id = fmt.Sprintf("legacy-compaction:%s:%d", p.session, seq)
		}
		p.compact = id
		return
	}
	if id == "" && p.version == 0 {
		id = p.compact
	}
	if id == "" {
		p.out.Stats.BadLines++
		p.out.PendingTail = true
		return
	}
	record, _ := json.Marshal([2]string{"compact", id})
	p.record(string(record), false, data.Model, "", row.Time, data.Usage, true)
}

func readUsage(raw jsontext.Value, e *model.UsageEvent) bool {
	var counts struct {
		Input     *uint64 `json:"inputTokens"`
		Output    *uint64 `json:"outputTokens"`
		Read      uint64  `json:"cacheReadTokens"`
		Write     uint64  `json:"cacheWriteTokens"`
		Reasoning uint64  `json:"reasoningTokens"`
	}
	if jsonv2.Unmarshal(raw, &counts) != nil || counts.Input == nil || counts.Output == nil {
		return false
	}
	e.InputTokens, e.OutputTokens = *counts.Input, *counts.Output
	e.CacheReadTokens, e.CacheWriteTokens = counts.Read, counts.Write
	return e.ValidateBuckets() == nil
}

// A damaged terminal sample occupies its slot. Dropping just the line could
// expose an earlier zero and incorrectly retract a settled message.
func (p *parser) record(id string, attempt bool, name, effort string, ms, usage jsontext.Value, valid bool) {
	if usage == nil && valid {
		return
	}
	if strings.TrimSpace(modelid.IdentityKey(name)) == "" {
		name = p.activeModel
	}
	if name == "" {
		name = model.UnknownModel
	}
	t, ok := number(ms)
	ts, err := timeutil.TimestampFromUnixMillis(t)
	e := model.UsageEvent{Agent: model.DeepSeekHarness, Model: name, Project: p.project, SessionID: p.session, RecordID: id, TS: ts, SourcePath: p.path, Line: p.out.Stats.LinesSeen - 1, DSHAttempt: attempt}
	e.RequestSettings.ReasoningEffort = effort
	if p.project != model.UnknownProject {
		// Keep the project value without retaining the parser's working maps.
		project := p.project
		e.EventCWD = &project
		e.SessionInitialCWD = &project
	}
	bad := !valid || !ok || err != nil || !readUsage(usage, &e)
	if bad {
		p.out.Stats.BadLines++
	}
	value := sample{event: e, damaged: bad, closed: !attempt}
	if idx, exists := p.byID[id]; exists {
		p.candidates[idx] = value
		return
	}
	p.byID[id] = len(p.candidates)
	p.candidates = append(p.candidates, value)
}
