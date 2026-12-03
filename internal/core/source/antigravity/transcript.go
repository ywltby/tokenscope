package antigravity

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source"
)

const (
	transcriptUnknownModel   = "unknown"
	transcriptUnknownProject = "(未知)"
)

type modelEvidenceKind uint8

const (
	modelAbsent modelEvidenceKind = iota
	modelConcrete
	modelMode
)

type transcriptSetting struct {
	kind modelEvidenceKind
	slug string
}

type transcriptStep struct {
	setting           transcriptSetting
	event             *model.UsageEvent
	planner           bool
	explicitModelMode bool
}

// parseTranscript uses only the supplied raw bytes. The full parse attaches
// their digest, while a candidate scan leaves hashing to the caller. No raw
// body content is retained in either result.
func parseTranscript(raw []byte, session string, project *string, sourcePath string, candidateOnly bool) (out source.FileParse, candidates []uint64) {
	if !candidateOnly {
		sum := sha256.Sum256(raw)
		encoded := hex.EncodeToString(sum[:])
		out.ContentSHA256 = &encoded
	}
	raw = bytes.TrimPrefix(raw, []byte{0xef, 0xbb, 0xbf})
	steps := make(map[uint64]transcriptStep)
	for line := range bytes.Lines(raw) {
		lineNo := out.Stats.LinesSeen
		out.Stats.LinesSeen++
		if len(bytes.Trim(line, " \t\n\f\r")) == 0 {
			continue
		}
		var header [len(transcriptHeaderFields)]transcriptValue
		if !readTranscriptFields(line, transcriptHeaderFields[:], header[:]) {
			out.Stats.BadLines++
			continue
		}
		kind, src, status := header[0].text, header[1].text, header[2].text
		index, hasIndex := header[3].integer, header[3].unsigned
		if kind == "USER_INPUT" && src == "USER_EXPLICIT" {
			if hasIndex {
				// A newer USER_INPUT at the same index replaces the older
				// setting even when its body provides no usable evidence.
				step := steps[index]
				step.setting = transcriptSetting{}
				var body [1]transcriptValue
				if readTranscriptFields(line, []string{"content"}, body[:]) {
					step.setting = transcriptModelSelection(body[0].text)
				}
				steps[index] = step
			}
			continue
		}
		planner := kind == "PLANNER_RESPONSE" && src == "MODEL"
		checkpoint := kind == "CHECKPOINT" && src == "SYSTEM"
		if status != "DONE" || !planner && !checkpoint {
			continue
		}
		if !header[6].present && !header[7].present && !header[8].present && !header[9].present {
			// Missing counters do not amount to a zero final observation.
			continue
		}
		if !hasIndex {
			out.Stats.BadLines++
			continue
		}
		wall := header[4].text
		if !strings.HasSuffix(wall, "Z") && !strings.HasSuffix(wall, "+00:00") {
			out.Stats.BadLines++
			continue
		}
		ts, err := source.ParseTimestamp(wall)
		if err != nil {
			out.Stats.BadLines++
			continue
		}
		valid := true
		for _, count := range header[6:] {
			if count.present && !count.unsigned {
				valid = false
				break
			}
		}
		if !valid {
			out.Stats.BadLines++
			continue
		}
		usage := &model.UsageEvent{
			TS: ts, Line: lineNo, InputTokens: header[6].integer, OutputTokens: header[7].integer,
			CacheWriteTokens: header[8].integer, CacheReadTokens: header[9].integer,
		}
		if usage.ValidateBuckets() != nil {
			out.Stats.BadLines++
			continue
		}
		rawModel := strings.TrimSpace(header[5].text)
		evidence, _ := classifyModel(rawModel)
		if evidence == modelConcrete {
			usage.Model = rawModel
		}
		step := steps[index]
		step.event = usage
		step.planner = planner
		step.explicitModelMode = evidence == modelMode
		steps[index] = step
	}

	indexes := make([]uint64, 0, len(steps))
	for index := range steps {
		indexes = append(indexes, index)
	}
	slices.Sort(indexes)
	selection := ""
	for _, index := range indexes {
		step := steps[index]
		switch step.setting.kind {
		case modelConcrete:
			selection = step.setting.slug
		case modelMode:
			selection = ""
		}
		event := step.event
		if event == nil {
			continue
		}
		switch {
		case step.explicitModelMode:
			event.Model = transcriptUnknownModel
		case event.Model == "":
			event.Model = selection
			if event.Model == "" {
				event.Model = transcriptUnknownModel
			}
		default:
			selection = event.Model
		}
		zero := event.InputTokens == 0 && event.OutputTokens == 0 && event.CacheWriteTokens == 0 && event.CacheReadTokens == 0
		if candidateOnly {
			if step.planner && event.Model == transcriptUnknownModel && !zero {
				candidates = append(candidates, index)
			}
			continue
		}
		record := strconv.FormatUint(index, 10)
		if zero {
			out.Stats.SkippedZeroUsage++
			out.Retractions = append(out.Retractions, session+"|"+record)
			continue
		}
		event.Agent = model.AntigravityCLI
		event.SessionID = session
		event.RecordID = record
		event.SourcePath = sourcePath
		event.Project = transcriptUnknownProject
		if project != nil {
			workspace := *project
			event.Project = workspace
			event.SessionInitialCWD = &workspace
			event.EventCWD = &workspace
		}
		out.Events = append(out.Events, *event)
	}
	out.Stats.Events = uint64(len(out.Events))
	return
}

var transcriptHeaderFields = [...]string{
	"type", "source", "status", "step_index", "created_at", "model",
	"input_tokens", "output_tokens", "cache_write_tokens", "cache_read_tokens",
}

type transcriptValue struct {
	text              string
	integer           uint64
	present, unsigned bool
}

// The baseline deserializes recognized fields as Serde Value, ignoring the
// bodies of unrelated fields. The decoder therefore skips unconsumed data
// and checks strings only where Serde would decode them. Headers and the
// optional USER_INPUT body are independent reads of the same physical line.
func readTranscriptFields(line []byte, names []string, values []transcriptValue) bool {
	d := jsontext.NewDecoder(bytes.NewReader(line), jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	open, err := d.ReadToken()
	if err != nil {
		return false
	}
	switch open.Kind() {
	case '{':
		for d.PeekKind() != '}' {
			field, err := d.ReadValue()
			if err != nil || !field.IsValid() {
				return false
			}
			var name string
			if json.Unmarshal(field, &name) != nil {
				return false
			}
			ix := slices.Index(names, name)
			if ix < 0 {
				if d.SkipValue() != nil {
					return false
				}
				continue
			}
			if values[ix].present || !readTranscriptValue(d, &values[ix]) {
				return false
			}
		}
	case '[':
		// Serde's derived struct also accepts a positional representation.
		// Omitted trailing fields use the defaults declared on StepHeader.
		for ix := 0; d.PeekKind() != ']'; ix++ {
			if ix >= len(values) || !readTranscriptValue(d, &values[ix]) {
				return false
			}
		}
	default:
		return false
	}
	if _, err := d.ReadToken(); err != nil {
		return false
	}
	_, err = d.ReadToken()
	return err == io.EOF
}

func readTranscriptValue(d *jsontext.Decoder, out *transcriptValue) bool {
	raw, err := d.ReadValue()
	if err != nil {
		return false
	}
	out.present = true
	switch raw.Kind() {
	case '"':
		// Unlike encoding/json v1, a consumed Serde string rejects a
		// malformed UTF-8 byte or an unpaired escaped surrogate.
		return raw.IsValid() && json.Unmarshal(raw, &out.text) == nil
	case '0':
		// Serde Value accepts finite floats and wide integers that fit
		// its float representation, but as_u64 accepts only u64 integers.
		if _, err := strconv.ParseFloat(string(raw), 64); err != nil {
			return false
		}
		out.integer, err = strconv.ParseUint(string(raw), 10, 64)
		out.unsigned = err == nil
	case '{', '[':
		// Maps inside an arbitrary Value are not typed fields. Duplicate
		// keys remain accepted here, and the value is not retained.
		if !raw.IsValid(jsontext.AllowDuplicateNames(true)) {
			return false
		}
		var ignored any
		return json.Unmarshal(raw, &ignored) == nil
	}
	return true
}

func transcriptModelSelection(content string) (chosen transcriptSetting) {
	const open = "<USER_SETTINGS_CHANGE>"
	const close = "</USER_SETTINGS_CHANGE>"
	const prefix = "The user changed setting `Model Selection` from "
	last := strings.LastIndex(content, "</USER_REQUEST>")
	if last < 0 {
		return chosen
	}
	tail := content[last+len("</USER_REQUEST>"):]
	for {
		_, after, found := strings.Cut(tail, open)
		if !found {
			break
		}
		block, remaining, closed := strings.Cut(after, close)
		if !closed {
			break
		}
		tail = remaining
		if strings.Contains(block, open) {
			continue
		}
		for line := range strings.SplitSeq(block, "\n") {
			rest, ok := strings.CutPrefix(strings.TrimLeftFunc(line, unicode.IsSpace), prefix)
			if !ok {
				continue
			}
			old, next, ok := strings.Cut(rest, " to ")
			if !ok || strings.TrimSpace(old) == "" {
				continue
			}
			for i := range len(next) {
				if next[i] != '.' || !transcriptSettingPeriod(next[i+1:]) {
					continue
				}
				name := strings.Trim(strings.TrimSpace(next[:i]), "`")
				if k, slug := classifyModel(name); k != modelAbsent {
					chosen = transcriptSetting{kind: k, slug: slug}
				}
				break
			}
		}
	}
	return chosen
}

func transcriptSettingPeriod(rest string) bool {
	if rest == "" {
		return true
	}
	switch rest[0] {
	case ' ', '\t', '\n', '\f', '\r', '<', '`':
		return true
	}
	return false
}

// classifyModel is shared by the transcript and native metadata. Only a
// concrete result yields a normalized slug for settings/native projection.
func classifyModel(name string) (modelEvidenceKind, string) {
	name = strings.TrimSpace(name)
	if transcriptModelMissing(name) || strings.ContainsAny(name, "<>") || strings.ContainsFunc(name, unicode.IsControl) {
		return modelAbsent, ""
	}
	slug := name
	isSeparator := func(r rune) bool { return unicode.IsSpace(r) || r == '(' || r == ')' }
	if strings.ContainsFunc(name, isSeparator) {
		parts := strings.FieldsFunc(name, isSeparator)
		for i := range parts {
			parts[i] = transcriptASCIILower(parts[i])
		}
		slug = strings.Join(parts, "-")
	}
	leaf := slug[strings.LastIndexByte(slug, '/')+1:]
	base, _, _ := strings.Cut(leaf, ":")
	if transcriptModelMissing(slug) || strings.Trim(base, "-._") == "" {
		return modelAbsent, ""
	}
	switch transcriptASCIILower(slug) {
	case "orchestrator-carbon", "orchestrator-argon", "orchestrator-neon",
		"gemini-pro-orchestrator", "gemini-pro-orchestrator-argon", "gemini-pro-orchestrator-g1-pro",
		"gemini-pro-orchestrator-neon", "gemini-flash-worker-agy", "gemini-flash":
		return modelMode, ""
	}
	return modelConcrete, slug
}

func transcriptModelMissing(s string) bool {
	switch transcriptASCIILower(s) {
	case "", "none", transcriptUnknownModel:
		return true
	}
	return false
}

func transcriptASCIILower(s string) string {
	for i := range len(s) {
		if s[i] >= 'A' && s[i] <= 'Z' {
			b := []byte(s)
			for j := i; j < len(b); j++ {
				if b[j] >= 'A' && b[j] <= 'Z' {
					b[j] += 'a' - 'A'
				}
			}
			return string(b)
		}
	}
	return s
}
