package golden

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/model"
)

// ApprovedDifference is a locally approved historical defect correction.
// Both values are tested after normalization. A nil RawMessage means absent,
// not the JSON literal null. Pointer is an exact RFC 6901 path, never a mask.
type ApprovedDifference struct {
	Fixture string
	Pointer string
	Rust    json.RawMessage
	Go      json.RawMessage
}

type Options struct {
	Fixture          string
	RustRoot, GoRoot string
	Approved         []ApprovedDifference
}

type Difference struct {
	Pointer  string
	Rust, Go json.RawMessage
}

// Mismatch retains every difference in deterministic path traversal order.
type Mismatch struct {
	Fixture             string
	Differences         []Difference
	UnobservedApprovals []string
}

func (m *Mismatch) Error() string {
	var message strings.Builder
	fmt.Fprintf(&message, "golden fixture %q differs (%d differences)", m.Fixture, len(m.Differences))
	for _, d := range m.Differences {
		fmt.Fprintf(&message, "\n  %q: Rust %s; Go %s", d.Pointer, describeValue(d.Rust), describeValue(d.Go))
	}
	for _, pointer := range m.UnobservedApprovals {
		fmt.Fprintf(&message, "\n  %q: exact approved pair was not observed", pointer)
	}
	return message.String()
}

func describeValue(raw json.RawMessage) string {
	if raw == nil {
		return "<missing>"
	}
	return string(raw)
}

// Normalize creates a portable document without rounding amounts, reordering
// arrays or dropping any facts. Its only elisions are named session fields.
func Normalize(raw []byte, workspaceRoot string) ([]byte, error) {
	doc, err := normalized(raw, workspaceRoot)
	if err != nil {
		return nil, err
	}
	return encodeExact(doc)
}

func normalized(raw []byte, root string) (any, error) {
	doc, err := decodeExact(raw)
	if err != nil {
		return nil, err
	}
	workspace, err := newWorkspace(root)
	if err != nil {
		return nil, err
	}
	normalizeDocument(asMap(doc), workspace)
	return doc, nil
}

func decodeExact(raw []byte) (any, error) {
	// encoding/json's UseNumber preserves arbitrary numeric spellings but
	// its legacy decoder otherwise accepts duplicate keys and broken UTF-8.
	// Reject those before the data can collapse to the same Go value.
	if !jsontext.Value(raw).IsValid() {
		return nil, errors.New("invalid or ambiguous JSON (malformed syntax, duplicate names or invalid Unicode)")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var v any
	if err := decoder.Decode(&v); err != nil {
		return nil, err
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return nil, errors.New("expected exactly one JSON value")
	}
	return v, nil
}

func encodeExact(value any) ([]byte, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(out.Bytes(), []byte{'\n'}), nil
}

func Compare(rust, goOutput []byte, opts Options) error {
	want, err := normalized(rust, opts.RustRoot)
	if err != nil {
		return fmt.Errorf("fixture %q Rust input: %w", opts.Fixture, err)
	}
	got, err := normalized(goOutput, opts.GoRoot)
	if err != nil {
		return fmt.Errorf("fixture %q Go input: %w", opts.Fixture, err)
	}
	approved, err := prepareApprovals(opts)
	if err != nil {
		return err
	}
	result := &Mismatch{Fixture: opts.Fixture}
	compareNode("", valueAt{want, true}, valueAt{got, true}, approved, result)
	for pointer, pair := range approved {
		if !pair.observed {
			result.UnobservedApprovals = append(result.UnobservedApprovals, pointer)
		}
	}
	if len(result.Differences) == 0 && len(result.UnobservedApprovals) == 0 {
		return nil
	}
	slices.Sort(result.UnobservedApprovals)
	return result
}

type valueAt struct {
	value   any
	present bool
}

func (v valueAt) equal(other valueAt) bool {
	return v.present == other.present && reflect.DeepEqual(v.value, other.value)
}

func (v valueAt) raw() json.RawMessage {
	if !v.present {
		return nil
	}
	// Values only come from decodeExact or replacements with valid strings.
	b, err := encodeExact(v.value)
	if err != nil {
		panic(err)
	}
	return b
}

func parseApproval(raw json.RawMessage) (valueAt, error) {
	if raw == nil {
		return valueAt{}, nil
	}
	value, err := decodeExact(raw)
	return valueAt{value, true}, err
}

type approvalPair struct {
	rust, goValue valueAt
	observed      bool
}

func prepareApprovals(opts Options) (map[string]*approvalPair, error) {
	out := make(map[string]*approvalPair)
	for _, a := range opts.Approved {
		if a.Fixture == "" || !validApprovalPointer(a.Pointer) {
			return nil, fmt.Errorf("invalid golden approved difference fixture %q or exact pointer %q", a.Fixture, a.Pointer)
		}
		if a.Fixture != opts.Fixture {
			continue
		}
		if _, exists := out[a.Pointer]; exists {
			return nil, fmt.Errorf("fixture %q has duplicate approval for %q", opts.Fixture, a.Pointer)
		}
		rust, err := parseApproval(a.Rust)
		if err != nil {
			return nil, fmt.Errorf("fixture %q approval %q Rust value: %w", opts.Fixture, a.Pointer, err)
		}
		got, err := parseApproval(a.Go)
		if err != nil {
			return nil, fmt.Errorf("fixture %q approval %q Go value: %w", opts.Fixture, a.Pointer, err)
		}
		if rust.equal(got) {
			return nil, fmt.Errorf("fixture %q approval %q has no exact difference", opts.Fixture, a.Pointer)
		}
		out[a.Pointer] = &approvalPair{rust: rust, goValue: got}
	}
	return out, nil
}

func validApprovalPointer(p string) bool {
	if !strings.HasPrefix(p, "/") {
		return false // an approval may not exempt the whole fixture
	}
	for _, component := range strings.Split(p[1:], "/") {
		if component == "*" || component == "**" {
			return false
		}
		for i := 0; i < len(component); i++ {
			if component[i] == '~' {
				i++
				if i == len(component) || component[i] != '0' && component[i] != '1' {
					return false
				}
			}
		}
	}
	return true
}

func compareNode(pointer string, rust, goValue valueAt, approved map[string]*approvalPair, out *Mismatch) {
	if pair := approved[pointer]; pair != nil && rust.equal(pair.rust) && goValue.equal(pair.goValue) {
		pair.observed = true
		return
	}
	rustMap, rustMapOK := rust.value.(map[string]any)
	goMap, goMapOK := goValue.value.(map[string]any)
	if rustMapOK && goMapOK {
		keys := make([]string, 0, max(len(rustMap), len(goMap)))
		for key := range rustMap {
			keys = append(keys, key)
		}
		for key := range goMap {
			if _, exists := rustMap[key]; !exists {
				keys = append(keys, key)
			}
		}
		slices.Sort(keys)
		for _, key := range keys {
			r, rOK := rustMap[key]
			g, gOK := goMap[key]
			compareNode(pointer+"/"+escapePointerPart(key), valueAt{r, rOK}, valueAt{g, gOK}, approved, out)
		}
		return
	}
	rustArr, rustArrOK := rust.value.([]any)
	goArr, goArrOK := goValue.value.([]any)
	if rustArrOK && goArrOK {
		for i := range max(len(rustArr), len(goArr)) {
			var r, g valueAt
			if i < len(rustArr) {
				r = valueAt{rustArr[i], true}
			}
			if i < len(goArr) {
				g = valueAt{goArr[i], true}
			}
			compareNode(pointer+"/"+strconv.Itoa(i), r, g, approved, out)
		}
		return
	}
	if !rust.equal(goValue) {
		out.Differences = append(out.Differences, Difference{Pointer: pointer, Rust: rust.raw(), Go: goValue.raw()})
	}
}

func escapePointerPart(part string) string {
	return strings.ReplaceAll(strings.ReplaceAll(part, "~", "~0"), "/", "~1")
}

func asMap(value any) map[string]any {
	m, _ := value.(map[string]any)
	return m
}

func eachRecord(value any, visit func(map[string]any)) {
	rows, _ := value.([]any)
	for _, row := range rows {
		if m := asMap(row); m != nil {
			visit(m)
		}
	}
}

func normalizeDocument(doc map[string]any, root workspacePath) {
	for _, raw := range asMap(doc["queries"]) {
		q := asMap(raw)
		summary := asMap(q["summary"])
		delete(summary, "query_id")
		delete(summary, "generated_at")
		root.revisionField(summary)
		root.ownershipWarnings(summary)
		eachRecord(summary["sources"], func(source map[string]any) {
			delete(asMap(source["stats"]), "duplicates_dropped")
		})
		if summary["by"] == "project" {
			eachRecord(summary["groups"], func(group map[string]any) {
				root.fields(group, "key")
			})
		}
		normalizeEvents(asMap(q["events"]), root)
		for _, value := range asMap(q["drills"]) {
			normalizeEvents(asMap(value), root)
		}
	}
	root.fields(asMap(doc["pricing"]), "path", "modelsdev_path", "openrouter_path")
	eachRecord(doc["source_status"], func(status map[string]any) {
		root.fields(status, "dir")
		eachRecord(status["diagnostics"], func(fault map[string]any) {
			root.fields(fault, "path", "peer")
		})
	})
	history := asMap(doc["history"])
	// Native event/origin identities must already be verified and
	// canonicalized by the exporters. Their digests are ordinary exact data.
	eachRecord(history["source_files"], func(row map[string]any) {
		root.fields(row, "root", "path")
	})
	eachRecord(history["usage_events"], func(row map[string]any) {
		root.fields(row, "project_key", "session_initial_cwd", "event_cwd")
	})
	eachRecord(history["import_runs"], func(row map[string]any) {
		root.fields(row, "source_path")
	})
	eachRecord(history["event_file_observations"], func(row map[string]any) {
		root.fields(row, "source_file", "project_key", "session_initial_cwd", "event_cwd")
	})
}

func normalizeEvents(eventList map[string]any, root workspacePath) {
	delete(eventList, "query_id")
	root.revisionField(eventList)
	root.ownershipWarnings(eventList)
	eachRecord(eventList["rows"], func(row map[string]any) {
		delete(row, "cursor")
		root.fields(row, "project", "session_initial_cwd", "event_cwd")
	})
}

type workspacePath struct {
	windows    bool
	components []string
}

func newWorkspace(raw string) (workspacePath, error) {
	if raw == "" {
		return workspacePath{}, nil // an already normalized fixture
	}
	windowsPath := normalizeWindowsPath(raw)
	if isDrive(windowsPath) || isUNC(windowsPath) {
		return workspacePath{true, strings.Split(strings.TrimRight(windowsPath, "/"), "/")}, nil
	}
	if strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//") {
		return workspacePath{false, strings.Split(strings.TrimRight(raw, "/"), "/")}, nil
	}
	return workspacePath{}, fmt.Errorf("workspace root %q is not an absolute lexical path", raw)
}

func normalizeWindowsPath(raw string) string {
	s := strings.ReplaceAll(raw, "\\", "/")
	switch {
	case len(s) >= 8 && strings.EqualFold(s[:8], "//?/UNC/"):
		return "//" + s[8:]
	case len(s) >= 4 && strings.HasPrefix(s, "//?/") && isDrive(s[4:]):
		return s[4:]
	default:
		return s
	}
}

func isDrive(s string) bool {
	return len(s) >= 3 && s[1] == ':' && s[2] == '/' &&
		(s[0] >= 'a' && s[0] <= 'z' || s[0] >= 'A' && s[0] <= 'Z')
}

func isUNC(s string) bool {
	if !strings.HasPrefix(s, "//") || strings.HasPrefix(s, "//?/") || strings.HasPrefix(s, "//./") {
		return false
	}
	parts := strings.SplitN(s[2:], "/", 3)
	return len(parts) >= 2 && parts[0] != "" && parts[1] != ""
}

func (r workspacePath) portable(raw string) string {
	if r.components == nil {
		return raw
	}
	candidate := raw
	equal := func(a, b string) bool { return a == b }
	if r.windows {
		candidate = normalizeWindowsPath(raw)
		if !isDrive(candidate) && !isUNC(candidate) {
			return raw
		}
		equal = strings.EqualFold
	} else if !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") {
		return raw
	}
	parts := strings.Split(candidate, "/")
	if len(parts) < len(r.components) {
		return raw
	}
	for i, expected := range r.components {
		if !equal(expected, parts[i]) {
			return raw
		}
	}
	relative := parts[len(r.components):]
	for _, component := range relative {
		if component == ".." {
			return raw
		}
	}
	const workspacePlaceholder = "<WORKSPACE_ROOT>"
	if len(relative) == 0 {
		return workspacePlaceholder
	}
	return workspacePlaceholder + "/" + strings.Join(relative, "/")
}

func (r workspacePath) fields(m map[string]any, fields ...string) {
	for _, name := range fields {
		if raw, ok := m[name].(string); ok {
			m[name] = r.portable(raw)
		}
	}
}

func (r workspacePath) revisionField(m map[string]any) {
	const name = "pricing_revision"
	raw, ok := m[name].(string)
	if !ok {
		return
	}
	parts := strings.Split(raw, "|")
	if len(parts) != 4 {
		return
	}
	version, ok := strings.CutPrefix(parts[0], "rules:")
	if !ok || !asciiDecimal(version) {
		return
	}
	for i := 1; i < len(parts); i++ {
		part := parts[i]
		switch {
		case part == "-:none":
		case strings.HasSuffix(part, ":missing"):
			parts[i] = r.portable(strings.TrimSuffix(part, ":missing")) + ":missing"
		default:
			// File paths may have a Windows drive colon. The source-state
			// delimiter, not a general colon split, identifies the one path
			// component. An error detail is separate and remains unchanged.
			index := strings.LastIndex(part, ":sha:")
			if index == -1 {
				index = strings.Index(part, ":failed:")
			}
			if index < 0 {
				return
			}
			parts[i] = r.portable(part[:index]) + part[index:]
		}
	}
	m[name] = strings.Join(parts, "|")
}

// ownershipWarnings recognizes just the report's structured file-conflict
// grammar. The path may itself include the separator text, so locate the
// final clause and verify every actor before mapping its path component.
func (r workspacePath) ownershipWarnings(m map[string]any) {
	const prefix = "文件归属冲突："
	const separator = " 同时被 "
	const suffix = " 认领；本轮隔离该文件（其余来源照常读取）"
	warnings, _ := m["warnings"].([]any)
	for i, v := range warnings {
		text, ok := v.(string)
		if !ok {
			continue
		}
		body, ok := strings.CutPrefix(text, prefix)
		if !ok {
			continue
		}
		body, ok = strings.CutSuffix(body, suffix)
		at := strings.LastIndex(body, separator)
		if !ok || at <= 0 {
			continue
		}
		parties := strings.Split(body[at+len(separator):], " 与 ")
		if len(parties) < 2 {
			continue
		}
		valid := true
		for _, name := range parties {
			if _, err := model.ParseAgentKind(name); err != nil {
				valid = false
				break
			}
		}
		if valid {
			warnings[i] = prefix + r.portable(body[:at]) + body[at:] + suffix
		}
	}
}

func asciiDecimal(s string) bool {
	if s == "" {
		return false
	}
	for _, ch := range []byte(s) {
		if ch < '0' || ch > '9' {
			return false
		}
	}
	return true
}
