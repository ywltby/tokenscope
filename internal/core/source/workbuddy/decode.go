package workbuddy

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"slices"
	"strconv"
)

type transcriptLine struct {
	session, cwd, messageID, model, requestModel string
	timestamp                                    json.RawMessage
	rawUsage                                     *rawUsage
}

func decodeLine(line string) (transcriptLine, bool) {
	fields, ok := decodeFields([]byte(line), "sessionId", "cwd", "timestamp", "providerData")
	if !ok || !validValue(fields[1]) || !validValue(fields[2]) {
		return transcriptLine{}, false
	}
	var row transcriptLine
	if len(fields[0]) != 0 {
		row.session, ok = stringField(fields[0])
		if !ok {
			return transcriptLine{}, false
		}
	}
	row.cwd, _ = stringField(fields[1])
	row.timestamp = fields[2]
	if absent(fields[3]) {
		return row, true
	}
	provider, ok := decodeFields(fields[3], "messageId", "model", "requestModelId", "rawUsage")
	if !ok || !validValue(provider[1]) || !validValue(provider[2]) {
		return transcriptLine{}, false
	}
	if !absent(provider[0]) {
		row.messageID, ok = stringField(provider[0])
		if !ok {
			return transcriptLine{}, false
		}
	}
	row.model, _ = stringField(provider[1])
	row.requestModel, _ = stringField(provider[2])
	if absent(provider[3]) {
		return row, true
	}
	usage, ok := decodeFields(provider[3], "prompt_tokens", "completion_tokens", "prompt_tokens_details", "prompt_cache_hit_tokens", "cache_creation_input_tokens")
	if !ok || !validValue(usage[0]) || !validValue(usage[1]) || !validValue(usage[3]) || !validValue(usage[4]) {
		return transcriptLine{}, false
	}
	row.rawUsage = &rawUsage{prompt: usage[0], output: usage[1], fallbackCached: usage[3], cacheWrite: usage[4]}
	if !absent(usage[2]) {
		details, ok := decodeFields(usage[2], "cached_tokens")
		if !ok || !validValue(details[0]) {
			return transcriptLine{}, false
		}
		row.rawUsage.cached = details[0]
	}
	return row, true
}

// decodeFields mirrors these Serde structs rather than Go's case-insensitive
// struct-key matching. Duplicated recognized keys are errors; other fields
// are ignored. Serde also supports positional arrays for the same structs,
// with their #[serde(default)] fields filled in when the array is shorter.
func decodeFields(raw []byte, names ...string) ([]json.RawMessage, bool) {
	raw = bytes.Trim(raw, " \t\r\n")
	if len(raw) == 0 {
		return nil, false
	}
	out := make([]json.RawMessage, len(names))
	switch raw[0] {
	case '[':
		var positional []json.RawMessage
		if err := json.Unmarshal(raw, &positional); err != nil || len(positional) > len(names) {
			return nil, false
		}
		copy(out, positional)
	case '{':
		d := json.NewDecoder(bytes.NewReader(raw))
		if _, err := d.Token(); err != nil {
			return nil, false
		}
		for d.More() {
			keyStart := d.InputOffset()
			token, err := d.Token()
			name, isName := token.(string)
			if err != nil || !isName {
				return nil, false
			}
			keyJSON := bytes.TrimLeft(raw[keyStart:d.InputOffset()], " ,\t\r\n")
			if bytes.ContainsRune(keyJSON, '\\') && !jsontext.Value(keyJSON).IsValid() {
				return nil, false
			}
			var child json.RawMessage
			if err := d.Decode(&child); err != nil {
				return nil, false
			}
			if index := slices.Index(names, name); index >= 0 {
				if len(out[index]) != 0 {
					return nil, false
				}
				out[index] = child
			}
		}
		if end, err := d.Token(); err != nil || end != json.Delim('}') ||
			len(bytes.Trim(raw[d.InputOffset():], " \t\r\n")) != 0 {
			return nil, false
		}
	default:
		return nil, false
	}
	return out, true
}

// The relevant Option<Value> fields accept JSON null as absence. Unknown
// keys are not checked here, matching Serde's IgnoredAny handling.
func absent(raw json.RawMessage) bool {
	return len(raw) == 0 || bytes.Equal(raw, []byte("null"))
}

func stringField(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || raw[0] != '"' || !validValue(raw) {
		return "", false
	}
	var s string
	err := json.Unmarshal(raw, &s)
	return s, err == nil
}

// Go's legacy decoder replaces lone escaped UTF-16 surrogates; Serde rejects
// them for typed strings/Value. The strict check is limited to consumed data,
// not fields the Rust parser ignores.
func validValue(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return true
	}
	switch raw[0] {
	case '"':
		return !bytes.ContainsRune(raw, '\\') || jsontext.Value(raw).IsValid()
	case '{', '[':
		if !jsontext.Value(raw).IsValid(jsontext.AllowDuplicateNames(true)) {
			return false
		}
		var v any
		return json.Unmarshal(raw, &v) == nil
	case 't', 'f', 'n':
		return true
	default:
		// Raw JSON numbers are already syntactically checked. Overflow of
		// even the broadest Float representation is invalid to Serde Value.
		_, err := strconv.ParseFloat(string(raw), 64)
		return err == nil
	}
}
