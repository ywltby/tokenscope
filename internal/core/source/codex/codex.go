// Package codex parses usage from Codex rollout JSONL streams.
package codex

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelid"
	"github.com/ywltby/tokenscope/internal/core/source"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/core/source/projectpath"
)

const ParseRevision = "codex-settings-v5"

// Discover walks explicitly supplied roots, including sessions and archived
// sessions when configured. Missing ordinary roots are reported by the
// discovery planner. Acceptance paths go directly through the guarded walker.
func Discover(roots []string, ledger *discovery.DirVisitLedger, acceptanceRoot string) discovery.WalkResult {
	if ledger == nil {
		ledger = discovery.NewDirVisitLedger(false)
	}
	var result discovery.WalkResult
	for _, root := range roots {
		if acceptanceRoot == "" {
			if info, err := os.Stat(root); err != nil || !info.IsDir() {
				continue
			}
		}
		walk := discovery.WalkJSONLGuarded(root, model.Codex, ledger, acceptanceRoot)
		for _, candidate := range walk.Files {
			if IsRolloutCandidate(candidate) {
				result.Files = append(result.Files, candidate)
			}
		}
		result.Diagnostics = append(result.Diagnostics, walk.Diagnostics...)
	}
	slices.Sort(result.Files)
	result.Files = slices.Compact(result.Files)
	return result
}

// IsRolloutCandidate excludes the prompt-only CLI history from discovered JSONL
// files. Custom rollout filenames need not have a rollout prefix.
func IsRolloutCandidate(path string) bool {
	name := filepath.Base(path)
	const history = "history.jsonl"
	if len(name) != len(history) {
		return true
	}
	for i := range len(history) {
		c := name[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != history[i] {
			return true
		}
	}
	return false
}

// Parse reads one rollout. It does not open sourcePath or deduplicate facts
// across files. A failed read discards all partial results for this file.
func Parse(r io.Reader, sourcePath string) (source.FileParse, error) {
	p := parser{sourcePath: sourcePath}
	digest := sha256.New()
	if err := source.ForEachLine(io.TeeReader(r, digest), func(line string, lineNo uint64) error {
		p.ingest(line, lineNo)
		return nil
	}); err != nil {
		return source.FileParse{Stats: source.CollectStats{IOErrors: 1}}, err
	}
	p.discardWeak()
	p.out.Stats.Events = uint64(len(p.out.Events))
	encoded := hex.EncodeToString(digest.Sum(nil))
	p.out.ContentSHA256 = &encoded
	return p.out, nil
}

type scanState struct {
	session  string
	model    string
	settings model.RequestSettings
	tracker  projectpath.ProjectRootTracker
	initial  *string
	weak     *model.UsageEvent
	strong   *pendingResponse
}

type pendingResponse struct {
	usage
	index int
	quota bool
}

type mirrorState struct {
	// Each next token_usage_record terminates the old-parse window. One
	// pending mirror is enough even though each strong event emits immediately.
	index      int
	usage      usage
	oldSession string
}

type parser struct {
	sourcePath string
	state      scanState
	mirror     *mirrorState
	out        source.FileParse
}

func (p *parser) discardWeak() {
	if p.state.weak != nil {
		p.state.weak = nil
		p.out.Stats.IgnoredTokenUsageRecord++
	}
}

func (p *parser) resetSession() {
	p.discardWeak()
	p.state = scanState{}
}

func (s *scanState) observeModel(raw json.RawMessage) {
	name, ok := nonemptyString(raw)
	if !ok {
		return
	}
	if strings.TrimSpace(modelid.IdentityKey(name)) != "" {
		s.model = name
	} else if s.model == "" {
		// An explicit placeholder supplies no priceable identity. Preserve
		// the usage without replacing a valid model or guessing a price.
		s.model = model.CodexUnknownModel
	}
}

func (s *scanState) observeCWD(raw json.RawMessage) {
	if value, ok := asString(raw); ok {
		if normalized, ok := projectpath.Normalize(value); ok {
			if s.initial == nil {
				s.initial = &normalized
			}
			s.tracker.Observe(normalized)
		}
	}
}

func (p *parser) ingest(line string, lineNo uint64) {
	raw := []byte(line)
	// The old parser's mirror operates on raw JSON before the live parser
	// skips blank lines or validates a typed envelope.
	p.advanceMirror(raw, lineNo)
	if strings.TrimSpace(line) == "" {
		return
	}
	p.out.Stats.LinesSeen++
	record, ok := decodeRollout(raw)
	if !ok {
		p.out.Stats.BadLines++
		// Well-formed JSON may still contain an ill-typed envelope. Known
		// session and weak pair boundaries still take effect on those lines.
		if !validValue(raw, 0) {
			return
		}
		loose := object(raw)
		kind, _ := asString(loose["type"])
		switch {
		case kind == "session_meta":
			p.resetSession()
		case kind == "token_usage_record":
			p.discardWeak()
			p.out.Stats.IgnoredTokenUsageRecord++
		case kind == "event_msg" && hasKind(object(loose["payload"]), "token_count"):
			pl := object(loose["payload"])
			if !absent(pl["info"]) || !isObject(pl["rate_limits"]) {
				p.discardWeak()
			}
		}
		return
	}
	if record.kind == "session_meta" {
		p.resetSession()
	}
	pl := record.payload
	if pl == nil {
		if record.kind == "token_usage_record" {
			p.discardWeak()
			p.out.Stats.BadLines++
			p.out.Stats.IgnoredTokenUsageRecord++
		}
		return
	}
	switch record.kind {
	case "session_meta":
		session, ok := asString(pl.sessionID)
		if !ok {
			session, _ = asString(pl.id)
		}
		p.state.session = session
		p.state.observeCWD(pl.cwd)
	case "turn_context":
		p.state.strong = nil
		p.state.observeSettings(object(pl.turnSettings), false)
		p.state.observeModel(pl.model)
		p.state.observeCWD(pl.cwd)
	case "token_usage_record":
		p.ingestRecord(record, lineNo)
	case "event_msg":
		switch pl.kind {
		case "thread_settings_applied":
			settings := object(pl.threadSettings)
			p.state.observeModel(settings["model"])
			p.state.observeSettings(settings, true)
		case "token_count":
			p.ingestCount(record, lineNo)
		}
	}
}

func (p *parser) ingestRecord(record rollout, lineNo uint64) {
	p.discardWeak()
	pl := record.payload
	u, validUsage := decodeUsage(pl.usage, false)
	ts, validTime := timestamp(record.timestamp)
	if !validUsage || !validTime {
		p.out.Stats.BadLines++
		p.out.Stats.IgnoredTokenUsageRecord++
		return
	}
	if u.zero() {
		p.out.Stats.IgnoredTokenUsageRecord++
		return
	}
	thread, hasThread := nonemptyString(pl.threadID)
	response, hasResponse := nonemptyString(pl.responseID)
	var identity *model.CodexResponseIdentity
	if hasThread && hasResponse {
		identity = &model.CodexResponseIdentity{ThreadID: thread, ResponseID: response}
	}
	event := p.event(ts, lineNo, u, identity)
	if event == nil {
		p.out.Stats.IgnoredTokenUsageRecord++
		return
	}
	if identity == nil {
		// A usable record takes over the pairing window even when only a
		// partial identity is available. Its count cannot attest to the
		// preceding response, including across a quota notification.
		p.state.strong = nil
		p.state.weak = event
		return
	}
	p.state.strong = &pendingResponse{usage: u, index: len(p.out.Events)}
	p.mirror = &mirrorState{index: len(p.out.Events), usage: u, oldSession: p.state.session}
	p.out.Events = append(p.out.Events, *event)
}

func (p *parser) ingestCount(record rollout, lineNo uint64) {
	pl := record.payload
	if !pl.hasInfo && isObject(pl.rateLimits) {
		if _, valid := timestamp(record.timestamp); !valid {
			p.out.Stats.BadLines++
		}
		if strong := p.state.strong; strong != nil {
			strong.quota = true
		}
		return
	}
	if p.state.weak != nil {
		if pl.last != nil && pl.last.zero() {
			p.out.Events = append(p.out.Events, *p.state.weak)
			p.state.weak = nil
			return
		}
		p.discardWeak()
	}
	if strong := p.state.strong; strong != nil {
		p.state.strong = nil
		// Matching raw components suppress a second observation even when
		// count's total or timestamp differs. A nonmatch consumes the marker
		// but is parsed as a normal count.
		if pl.last != nil && strong.matches(*pl.last) {
			if strong.quota {
				p.captureQuotaPair(strong, record, lineNo)
			}
			return
		}
	}
	ts, valid := timestamp(record.timestamp)
	if !valid {
		p.out.Stats.BadLines++
		return
	}
	if pl.last == nil {
		p.out.Stats.BadLines++
		return
	}
	if event := p.event(ts, lineNo, *pl.last, nil); event != nil {
		p.out.Events = append(p.out.Events, *event)
	}
}

// Only a count that v7 would really have emitted can be used for repair.
// A malformed suppressed count must not affect live parse statistics.
func (p *parser) captureQuotaPair(strong *pendingResponse, record rollout, lineNo uint64) {
	ts, valid := timestamp(record.timestamp)
	if !valid {
		return
	}
	old := parser{state: p.state, sourcePath: p.sourcePath}
	if count := old.event(ts, lineNo, *record.payload.last, nil); count != nil {
		p.out.CodexQuotaPairs = append(p.out.CodexQuotaPairs, source.CodexQuotaPair{Record: p.out.Events[strong.index], Count: *count})
	}
}

func timestamp(raw *string) (time.Time, bool) {
	if raw == nil {
		return time.Time{}, false
	}
	t, err := source.ParseTimestamp(*raw)
	return t, err == nil
}

func (p *parser) event(ts time.Time, lineNo uint64, u usage, id *model.CodexResponseIdentity) *model.UsageEvent {
	if u.zero() {
		p.out.Stats.SkippedZeroUsage++
		return nil
	}
	total, totalErr := model.CheckedAddU64(u.input, u.output)
	cached, cacheErr := model.CheckedAddU64(u.read, u.write)
	if totalErr != nil || cacheErr != nil || u.total != total || cached > u.input {
		p.out.Stats.BadLines++
		return nil
	}
	if p.state.model == "" {
		p.out.Stats.SkippedNoModel++
		return nil
	}
	if p.state.session == "" {
		p.out.Stats.BadLines++
		return nil
	}
	project, ok := p.state.tracker.Root()
	if !ok {
		project = model.UnknownProject
	}
	out := model.UsageEvent{
		TS: ts, Agent: model.Codex, Model: p.state.model, SessionID: p.state.session,
		RequestSettings: p.state.settings,
		Project:         project, SessionInitialCWD: p.state.initial, CodexResponse: id, Line: lineNo,
		SourcePath: p.sourcePath, InputTokens: u.input - cached, OutputTokens: u.output,
		CacheReadTokens: u.read, CacheWriteTokens: u.write,
	}
	if cwd, ok := p.state.tracker.CWD(); ok {
		out.EventCWD = &cwd
	}
	if id != nil {
		out.SessionID = id.ThreadID
		out.RecordID = id.ResponseID
	}
	if err := out.ValidateBuckets(); err != nil {
		p.out.Stats.BadLines++
		return nil
	}
	return &out
}

// advanceMirror reconstructs the v6 source key, independently of v7's
// duplicate-observation window. Session/record, bad JSON, and the first count
// end this lookup. A valid turn_context does not end the old parser's window.
func (p *parser) advanceMirror(raw []byte, lineNo uint64) {
	m := p.mirror
	if m == nil {
		return
	}
	if !validValue(raw, 0) {
		p.mirror = nil
		return
	}
	top := object(raw)
	kind, _ := asString(top["type"])
	switch kind {
	case "session_meta", "token_usage_record":
		p.mirror = nil
	case "event_msg":
		rawPayload, present := top["payload"]
		if !present {
			p.mirror = nil
			return
		}
		pl := object(rawPayload)
		if !hasKind(pl, "token_count") {
			return
		}
		p.mirror = nil
		u, ok := decodeUsage(object(pl["info"])["last_token_usage"], false)
		if !ok {
			return
		}
		event := &p.out.Events[m.index]
		old := *event
		switch {
		case u.zero():
			// The old compaction fact used the record's timestamp and line.
		case u.matches(m.usage):
			s, ok := asString(top["timestamp"])
			if !ok {
				return
			}
			ts, err := source.ParseTimestamp(s)
			if err != nil {
				return
			}
			old.TS, old.Line = ts, lineNo
		default:
			return
		}
		old.SessionID, old.RecordID = m.oldSession, ""
		key := old.NativeSourceKey()
		event.CodexLegacyOrigin = &key
	}
}
