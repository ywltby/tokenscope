package openrouter

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/decimal"
)

type jsonFields map[string]json.RawMessage

func isAbsent(v json.RawMessage) bool { return len(v) == 0 || bytes.Equal(v, []byte("null")) }

// readFields follows Serde named-struct behavior: keys are exact, duplicate
// known fields reject the struct, and unmodeled fields are ignored. Raw price
// tokens are carried without converting through a generic JSON numeric value.
func readFields(raw []byte, names ...string) (jsonFields, error) {
	out := make(jsonFields)
	d := json.NewDecoder(bytes.NewReader(raw))
	start, err := d.Token()
	if err != nil {
		return nil, err
	}
	switch start {
	case json.Delim('{'):
		for d.More() {
			offset := d.InputOffset()
			key, err := d.Token()
			if err != nil {
				return nil, err
			}
			if !jsontext.Value(bytes.TrimLeft(raw[offset:d.InputOffset()], ", \t\r\n")).IsValid() {
				return nil, errors.New("invalid JSON object key")
			}
			var value json.RawMessage
			if err := d.Decode(&value); err != nil {
				return nil, err
			}
			for _, name := range names {
				if key != name {
					continue
				}
				if _, exists := out[name]; exists {
					return nil, fmt.Errorf("duplicate field %q", name)
				}
				out[name] = value
				break
			}
		}
	case json.Delim('['):
		for i := 0; d.More(); i++ {
			if i >= len(names) {
				return nil, errors.New("too many elements for struct")
			}
			var value json.RawMessage
			if err := d.Decode(&value); err != nil {
				return nil, err
			}
			out[names[i]] = value
		}
	default:
		return nil, errors.New("expected a JSON object")
	}
	if _, err := d.Token(); err != nil {
		return nil, err
	}
	if len(bytes.Trim(raw[d.InputOffset():], " \t\r\n")) != 0 {
		return nil, errors.New("unexpected trailing JSON content")
	}
	return out, nil
}

func optionalString(v json.RawMessage) (*string, error) {
	if isAbsent(v) {
		return nil, nil
	}
	var s string
	if v[0] != '"' || !jsontext.Value(v).IsValid() || json.Unmarshal(v, &s) != nil {
		return nil, errors.New("expected a string")
	}
	return &s, nil
}

func needString(fields jsonFields, key string) (string, error) {
	value, err := optionalString(fields[key])
	if err != nil || value == nil {
		return "", fmt.Errorf("%s: expected a string", key)
	}
	return *value, nil
}

func array(v json.RawMessage, required bool) ([]json.RawMessage, error) {
	if len(v) == 0 && !required {
		return nil, nil
	}
	var entries []json.RawMessage
	if len(v) == 0 || v[0] != '[' {
		return nil, errors.New("expected a JSON array")
	}
	if err := json.Unmarshal(v, &entries); err != nil {
		return nil, err
	}
	return entries, nil
}

func storedPrice(v json.RawMessage) (*decimal.Decimal, error) {
	if isAbsent(v) {
		return nil, nil
	}
	var value decimal.Decimal
	if err := json.Unmarshal(v, &value); err != nil {
		return nil, err
	}
	return &value, nil
}

func inputPrice(v json.RawMessage) (*decimal.Decimal, error) {
	if isAbsent(v) {
		return nil, nil
	}
	if len(v) > decimal.MaxTextBytes {
		return nil, decimal.ErrOutOfBounds
	}
	var value decimal.Decimal
	switch lead := v[0]; {
	case lead == '"':
		text, err := optionalString(v)
		if err != nil {
			return nil, err
		}
		trimmed := strings.TrimSpace(*text)
		if trimmed == "" {
			return nil, nil
		}
		value, err = decimal.ParseInput(trimmed)
		if err != nil {
			return nil, fmt.Errorf("价格串非法 %q: %w", trimmed, err)
		}
	case lead == '-' || lead >= '0' && lead <= '9':
		var err error
		value, err = decimal.ParseRawJSONNumber(string(v))
		if err != nil {
			return nil, fmt.Errorf("价格非法（须为有限非负）: %s: %w", v, err)
		}
	default:
		return nil, fmt.Errorf("价格类型非法（须为数字或数字字符串）: %s", v)
	}
	if value.IsNegative() {
		return nil, fmt.Errorf("价格非法（须为有限非负）: %s", value)
	}
	return &value, nil
}

func threshold(v json.RawMessage) (uint64, bool) {
	if isAbsent(v) || v[0] != '-' && (v[0] < '0' || v[0] > '9') {
		return 0, false
	}
	d, err := decimal.ParseRawJSONNumber(string(v))
	if err != nil || d.IsNegative() || d.LSBExp10() < 0 || d.MSBExp10() > 19 {
		return 0, false
	}
	value, err := strconv.ParseUint(d.String(), 10, 64)
	return value, err == nil
}

func storedUint(v json.RawMessage, bits int) (uint64, error) {
	if len(v) == 0 || v[0] < '0' || v[0] > '9' {
		return 0, errors.New("expected a nonnegative JSON integer")
	}
	return strconv.ParseUint(string(v), 10, bits)
}

func snapshotArray(raw []byte) (jsonFields, []json.RawMessage, []json.RawMessage, uint8, string, error) {
	f, err := readFields(raw, "v", "synced_at", "entries", "names")
	if err != nil {
		return nil, nil, nil, 0, "", err
	}
	v := uint64(1)
	if f["v"] != nil {
		v, err = storedUint(f["v"], 8)
		if err != nil {
			return nil, nil, nil, 0, "", fmt.Errorf("v: %w", err)
		}
	}
	syncedAt, err := needString(f, "synced_at")
	if err != nil {
		return nil, nil, nil, 0, "", err
	}
	entries, err := array(f["entries"], true)
	if err != nil {
		return nil, nil, nil, 0, "", fmt.Errorf("entries: %w", err)
	}
	names, err := array(f["names"], false)
	if err != nil {
		return nil, nil, nil, 0, "", fmt.Errorf("names: %w", err)
	}
	return f, entries, names, uint8(v), syncedAt, nil
}

func writeSnapshotJSON(out io.Writer, value any) error {
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(value)
}
