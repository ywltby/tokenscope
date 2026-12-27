package codex

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"io"
	"strconv"
	"strings"
)

type rollout struct {
	kind      string
	timestamp *string
	payload   *payload
}

type payload struct {
	kind                         string
	id, sessionID, cwd, model    json.RawMessage
	hasInfo                      bool
	last                         *usage
	rateLimits, usage            json.RawMessage
	threadID, responseID         json.RawMessage
	threadSettings, turnSettings json.RawMessage
}

type usage struct {
	input, output, read, write, total uint64
}

func (u usage) zero() bool {
	return u.input == 0 && u.output == 0 && u.read == 0 && u.write == 0
}

func (u usage) matches(v usage) bool {
	return u.input == v.input && u.output == v.output && u.read == v.read && u.write == v.write
}

func decodeRollout(raw []byte) (rollout, bool) {
	var out rollout
	fields, ok := structFields(raw, true, []string{"type", "timestamp", "payload"})
	if !ok {
		return out, false
	}
	if fields[0] != nil {
		out.kind, ok = asString(fields[0])
		if !ok {
			return out, false
		}
	}
	if !absent(fields[1]) {
		ts, ok := asString(fields[1])
		if !ok {
			return out, false
		}
		out.timestamp = &ts
	}
	if !absent(fields[2]) {
		pl, ok := decodePayload(fields[2])
		if !ok {
			return out, false
		}
		if out.kind == "turn_context" {
			pl.turnSettings = fields[2]
		}
		out.payload = &pl
	}
	return out, true
}

func decodePayload(raw []byte) (payload, bool) {
	var out payload
	fields, ok := structFields(raw, true, []string{
		"type", "id", "session_id", "cwd", "model", "info", "rate_limits", "usage",
		"thread_id", "response_id", "thread_settings",
	})
	if !ok {
		return out, false
	}
	if fields[0] != nil {
		out.kind, ok = asString(fields[0])
		if !ok {
			return out, false
		}
	}
	// These fields were deserialized through serde_json::Value even when
	// their shapes are later irrelevant. Unknown fields are only skipped.
	for _, f := range []json.RawMessage{fields[1], fields[2], fields[3], fields[4], fields[6], fields[7], fields[8], fields[9], fields[10]} {
		if f != nil && !validValue(f, 2) {
			return out, false
		}
	}
	out.id, out.sessionID, out.cwd, out.model = fields[1], fields[2], fields[3], fields[4]
	if !absent(fields[5]) {
		out.hasInfo = true
		info, ok := structFields(fields[5], true, []string{"last_token_usage"})
		if !ok {
			return out, false
		}
		if !absent(info[0]) {
			last, ok := decodeUsage(info[0], true)
			if !ok {
				return out, false
			}
			out.last = &last
		}
	}
	out.rateLimits, out.usage = fields[6], fields[7]
	out.threadID, out.responseID, out.threadSettings = fields[8], fields[9], fields[10]
	return out, true
}

func decodeUsage(raw []byte, rejectDuplicate bool) (usage, bool) {
	var out usage
	fields, ok := structFields(raw, rejectDuplicate, []string{
		"input_tokens", "output_tokens", "cached_input_tokens", "cache_write_input_tokens", "total_tokens",
	})
	if !ok {
		return out, false
	}
	for i, dst := range []*uint64{&out.input, &out.output, &out.read, &out.write, &out.total} {
		if fields[i] != nil {
			n, err := strconv.ParseUint(string(fields[i]), 10, 64)
			if err != nil {
				return out, false
			}
			*dst = n
		}
	}
	return out, true
}

// structFields models the Serde struct wire shape: exact field names, defaults
// only for missing fields, and rejection of duplicate known fields. Structs may
// also appear as ordered sequences. A usage decoded through a first-pass JSON
// value (record or legacy mirror) instead observes last-wins duplicate keys.
func structFields(raw []byte, rejectDuplicate bool, names []string) ([]json.RawMessage, bool) {
	fields := make([]json.RawMessage, len(names))
	dec := json.NewDecoder(bytes.NewReader(raw))
	begin, err := dec.Token()
	if err != nil {
		return nil, false
	}
	switch begin {
	case json.Delim('{'):
		for dec.More() {
			keyStart := dec.InputOffset()
			key, err := dec.Token()
			if err != nil {
				return nil, false
			}
			keyRaw := bytes.TrimLeft(raw[keyStart:dec.InputOffset()], " \t\r\n,")
			if !validStringEscapes(keyRaw) {
				return nil, false
			}
			var val json.RawMessage
			if err := dec.Decode(&val); err != nil {
				return nil, false
			}
			for i, name := range names {
				if name != key {
					continue
				}
				if rejectDuplicate && fields[i] != nil {
					return nil, false
				}
				fields[i] = val
				break
			}
		}
	case json.Delim('['):
		for i := 0; dec.More(); i++ {
			if i == len(fields) || dec.Decode(&fields[i]) != nil {
				return nil, false
			}
		}
	default:
		return nil, false
	}
	if _, err := dec.Token(); err != nil || len(bytes.Trim(raw[dec.InputOffset():], " \t\r\n")) != 0 {
		return nil, false
	}
	return fields, true
}

func object(raw []byte) map[string]json.RawMessage {
	if !isObject(raw) {
		return nil
	}
	var out map[string]json.RawMessage
	if json.Unmarshal(raw, &out) != nil {
		return nil
	}
	return out
}

func isObject(raw []byte) bool {
	raw = bytes.TrimLeft(raw, " \t\r\n")
	return len(raw) != 0 && raw[0] == '{'
}

func absent(raw []byte) bool {
	return len(raw) == 0 || bytes.Equal(raw, []byte("null"))
}

func hasKind(fields map[string]json.RawMessage, kind string) bool {
	v, _ := asString(fields["type"])
	return v == kind
}

func asString(raw []byte) (string, bool) {
	var value string
	if len(raw) == 0 || raw[0] != '"' || !validStringEscapes(raw) || json.Unmarshal(raw, &value) != nil {
		return "", false
	}
	return value, true
}

func validStringEscapes(raw []byte) bool {
	return !bytes.Contains(raw, []byte("\\u")) || jsontext.Value(raw).IsValid()
}

// A serde_json::Value rejects unpaired string escapes, excessive nesting, and
// non-finite JSON numbers. The tokenizer validates the syntax without losing
// integer precision for the subsequent typed parse or imposing duplicate-key
// rejection on the generic value path.
func validValue(raw []byte, parentDepth int) bool {
	const serdeRecursionLimit = 128
	dec := jsontext.NewDecoder(bytes.NewReader(raw), jsontext.AllowDuplicateNames(true))
	finished := false
	for {
		token, err := dec.ReadToken()
		if err != nil {
			return err == io.EOF && finished
		}
		if finished || parentDepth+dec.StackDepth() >= serdeRecursionLimit {
			return false
		}
		if token.Kind() == '0' {
			if _, err := strconv.ParseFloat(token.String(), 64); err != nil {
				return false
			}
		}
		finished = dec.StackDepth() == 0
	}
}

func nonemptyString(raw []byte) (string, bool) {
	s, ok := asString(raw)
	return s, ok && strings.TrimSpace(s) != ""
}
