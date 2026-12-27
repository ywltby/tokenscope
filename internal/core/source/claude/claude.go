// Package claude reads Claude Code usage and explicit project-map bindings.
package claude

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/core/source/projectpath"
)

const syntheticModel = "<synthetic>"

// Discover lists JSONL candidates, using the shared per-round directory ledger.
func Discover(root string, ledger *discovery.DirVisitLedger, acceptanceRoot string) discovery.WalkResult {
	if acceptanceRoot == "" {
		// Ordinary missing roots are diagnosed once at the collection boundary.
		info, err := os.Stat(root)
		if err != nil || !info.IsDir() {
			return discovery.WalkResult{}
		}
	}
	result := discovery.WalkJSONLGuarded(root, model.ClaudeCode, ledger, acceptanceRoot)
	sort.Strings(result.Files)
	return result
}

// Parse produces original observations without deduplication. The caller owns
// the already-open input. Only a caller-supplied mapping can replace a slug.
func Parse(r io.Reader, sourcePath, root string, mapping *ProjectMapping) (source.FileParse, error) {
	var out source.FileParse
	fallback := fileProject(sourcePath, root, mapping)
	contexts := make(map[sessionContext]*cwdTracker)
	// A later streaming block can omit settings from the same reply.
	type reply struct {
		sessionContext
		id, model string
	}
	settings := make(map[reply]model.RequestSettings)
	err := source.ForEachLine(r, func(line string, index uint64) error {
		if strings.TrimSpace(line) == "" {
			return nil
		}
		out.Stats.LinesSeen++
		record, ok := decodeLine(line)
		if !ok {
			out.Stats.BadLines++
			return nil
		}
		group := sessionContext{id: record.session, sidechain: record.sidechain}
		if cwd, valid := projectpath.Normalize(record.cwd); valid {
			context := contexts[group]
			if context == nil {
				context = &cwdTracker{initial: cwd}
				contexts[group] = context
			}
			context.paths.Observe(cwd)
		}

		if record.kind != "assistant" {
			return nil
		}
		msg := record.message
		if msg != nil && strings.TrimSpace(msg.model) == syntheticModel {
			out.Stats.SkippedSynthetic++
			return nil
		}
		if msg == nil || msg.usage == nil || strings.TrimSpace(msg.model) == "" || msg.id == "" {
			out.Stats.BadLines++
			return nil
		}
		ts, err := source.ParseTimestamp(record.timestamp)
		if err != nil {
			out.Stats.BadLines++
			return nil
		}
		usage := msg.usage
		event := model.UsageEvent{
			TS: ts, Agent: model.ClaudeCode, Model: msg.model, SessionID: record.session,
			Project: fallback, RecordID: msg.id, Line: index, SourcePath: sourcePath,
			InputTokens: usage.input, OutputTokens: usage.output,
			CacheWriteTokens: usage.write, CacheReadTokens: usage.read,
			CacheWrite5m: usage.five, CacheWrite1h: usage.hour, CacheWriteSplitKnown: usage.splitKnown,
		}
		if strings.TrimSpace(record.request) != "" && strings.TrimSpace(record.uuid) != "" {
			event.ClaudeCopy = &model.ClaudeCopyEvidence{RequestID: record.request, UUID: record.uuid}
		}
		context := contexts[group]
		if context == nil && group.sidechain {
			context = contexts[sessionContext{id: group.id}]
		}
		if context != nil {
			event.Project, _ = context.paths.Root()
			cwd, _ := context.paths.CWD()
			event.EventCWD = &cwd
			event.SessionInitialCWD = &context.initial
		}
		if event.ValidateBuckets() != nil {
			out.Stats.BadLines++
			return nil
		}
		key := reply{group, msg.id, msg.model}
		current := settings[key]
		if usage.speed != "" {
			current.SpeedTier = usage.speed
		}
		if record.perTurnEffort != "" {
			current.ReasoningEffort = record.perTurnEffort
		} else if current.ReasoningEffort == "" {
			current.ReasoningEffort = record.effort
		}
		if current != (model.RequestSettings{}) {
			settings[key] = current
			event.RequestSettings = current
		}
		out.Events = append(out.Events, event)
		return nil
	})
	if err != nil {
		return source.FileParse{Stats: source.CollectStats{IOErrors: 1}}, err
	}
	out.Stats.Events = uint64(len(out.Events))
	return out, nil
}

type sessionContext struct {
	id        string
	sidechain bool
}

type cwdTracker struct {
	initial string
	paths   projectpath.ProjectRootTracker
}

func fileProject(path, root string, mapping *ProjectMapping) string {
	if prefix, _ := filepath.Split(path); prefix == "" {
		return "(根目录)"
	}
	dir := filepath.Dir(path)
	rel, err := filepath.Rel(root, dir)
	switch {
	case err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)):
		rel = dir
	case rel == ".":
		return "(根目录)"
	}
	if identity, ok := mapping.Resolve(rel); ok {
		return identity
	}
	return rel
}

type lineRecord struct {
	kind, timestamp, session string
	sidechain                bool
	request, uuid, cwd       string
	effort, perTurnEffort    string
	message                  *messageRecord
}

type messageRecord struct {
	id, model string
	usage     *usageRecord
}

type usageRecord struct {
	input, output, write, read uint64
	five, hour                 uint64
	splitKnown                 bool
	speed                      string
}

func decodeLine(line string) (lineRecord, bool) {
	var rec lineRecord
	fields, ok := fieldsWithSettings([]byte(line), 8, "type", "isSidechain", "timestamp", "sessionId", "requestId", "uuid", "cwd", "message", "effort", "perTurnEffort")
	if !ok || !decodeString(fields[0], &rec.kind, false) || !decodeString(fields[2], &rec.timestamp, true) || !decodeString(fields[3], &rec.session, false) {
		return rec, false
	}
	if fields[1] != nil {
		switch string(fields[1]) {
		case "true":
			rec.sidechain = true
		case "false":
		default:
			return rec, false
		}
	}
	for i, target := range []*string{&rec.request, &rec.uuid, &rec.cwd} {
		raw := fields[4+i]
		if len(raw) == 0 {
			continue
		}
		value, valid := serdeValue(raw)
		if !valid {
			return rec, false
		}
		*target, _ = value.(string)
	}
	if !absent(fields[7]) {
		rec.message, ok = decodeMessage(fields[7])
	}
	if rec.kind == "assistant" {
		rec.effort = model.EffortIdentifier(settingString(fields[8]))
		rec.perTurnEffort = model.EffortIdentifier(settingString(fields[9]))
	}
	return rec, ok
}

func settingString(raw []byte) string {
	var s string
	if !absent(raw) && raw[0] == '"' {
		_ = json.Unmarshal(raw, &s)
	}
	return s
}

func decodeMessage(raw []byte) (*messageRecord, bool) {
	fields, ok := typedFields(raw, "id", "model", "usage")
	var msg messageRecord
	if !ok || !decodeString(fields[0], &msg.id, false) || !decodeString(fields[1], &msg.model, false) {
		return nil, false
	}
	if !absent(fields[2]) {
		msg.usage, ok = decodeUsage(fields[2])
	}
	return &msg, ok
}

func decodeUsage(raw []byte) (*usageRecord, bool) {
	fields, ok := fieldsWithSettings(raw, 5, "input_tokens", "output_tokens", "cache_creation_input_tokens", "cache_read_input_tokens", "cache_creation", "speed")
	if !ok {
		return nil, false
	}
	var usage usageRecord
	switch strings.ToLower(strings.TrimSpace(settingString(fields[5]))) {
	case "fast":
		usage.speed = "Fast"
	case "standard":
		usage.speed = "Standard"
	}
	for i, dest := range []*uint64{&usage.input, &usage.output, &usage.write, &usage.read} {
		if fields[i] == nil {
			continue
		}
		n, err := strconv.ParseUint(string(fields[i]), 10, 64)
		if err != nil {
			return nil, false
		}
		*dest = n
	}
	if !absent(fields[4]) {
		if _, valid := serdeValue(fields[4]); !valid {
			return nil, false
		}
		var values map[string]json.RawMessage
		if json.Unmarshal(fields[4], &values) == nil {
			five, firstErr := strconv.ParseUint(string(values["ephemeral_5m_input_tokens"]), 10, 64)
			hour, secondErr := strconv.ParseUint(string(values["ephemeral_1h_input_tokens"]), 10, 64)
			if sum, err := model.CheckedAddU64(five, hour); firstErr == nil && secondErr == nil && err == nil && sum == usage.write {
				usage.five, usage.hour, usage.splitKnown = five, hour, true
			}
		}
	}
	return &usage, true
}

func absent(raw []byte) bool { return raw == nil || bytes.Equal(raw, []byte("null")) }

func decodeString(raw []byte, out *string, nullable bool) bool {
	if raw == nil || (nullable && absent(raw)) {
		return true
	}
	return raw[0] == '"' && jsontext.Value(raw).IsValid() && json.Unmarshal(raw, out) == nil
}

// serdeValue matches the dynamic Value fields: meaningful strings stay
// Unicode, object names can repeat (the last wins), and out-of-range floating
// values still fail rather than becoming opaque evidence.
func serdeValue(raw []byte) (any, bool) {
	var value any
	if !jsontext.Value(raw).IsValid(jsontext.AllowDuplicateNames(true)) || json.Unmarshal(raw, &value) != nil {
		return nil, false
	}
	return value, true
}

// typedFields implements Serde's derived struct shape, including exact
// names, rejection of duplicate known fields, and optional sequence syntax.
// Unknown fields are consumed but not interpreted as typed observations.
func typedFields(raw []byte, names ...string) ([]json.RawMessage, bool) {
	return fieldsWithSettings(raw, len(names), names...)
}

// Optional settings never change validation of the original wire format.
func fieldsWithSettings(raw []byte, original int, names ...string) ([]json.RawMessage, bool) {
	fields := make([]json.RawMessage, len(names))
	d := json.NewDecoder(bytes.NewReader(raw))
	first, err := d.Token()
	if err != nil {
		return nil, false
	}
	switch first {
	case json.Delim('{'):
		for d.More() {
			start := d.InputOffset()
			name, err := d.Token()
			if err != nil || !jsontext.Value(bytes.TrimLeft(raw[start:d.InputOffset()], ", \t\r\n")).IsValid() {
				return nil, false
			}
			var val json.RawMessage
			if d.Decode(&val) != nil {
				return nil, false
			}
			for i, field := range names {
				if name == field {
					if fields[i] != nil {
						if i >= original {
							fields[i] = json.RawMessage("null")
							break
						}
						return nil, false
					}
					fields[i] = val
					break
				}
			}
		}
	case json.Delim('['):
		for i := 0; d.More(); i++ {
			if i == original || d.Decode(&fields[i]) != nil {
				return nil, false
			}
		}
	default:
		return nil, false
	}
	if _, err := d.Token(); err != nil || len(bytes.Trim(raw[d.InputOffset():], " \t\r\n")) != 0 {
		return nil, false
	}
	return fields, true
}
