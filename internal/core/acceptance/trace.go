//go:build acceptance

package acceptance

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const traceName = "acceptance-trace.jsonl"

type traceConfig struct {
	root        string
	pricingBase string
	opener      bool
}

type traceState struct {
	config traceConfig
	paths  Config
	mu     sync.Mutex
	seq    uint64
	offset uint64
	start  time.Time
}

var activeTrace atomic.Pointer[traceState]
var bootstrapTraceMu sync.Mutex

func envValue(name string) *string {
	if value, set := os.LookupEnv(name); set {
		return &value
	}
	return nil
}

func resolveTraceConfig(cfg Config, pricing, opener *string) (traceConfig, error) {
	root, err := cfg.checkedRoot()
	if err != nil {
		return traceConfig{}, err
	}
	result := traceConfig{root: root}
	if pricing != nil {
		const prefix = "http://127.0.0.1:"
		portText, ok := strings.CutPrefix(strings.TrimSuffix(*pricing, "/"), prefix)
		port, err := strconv.ParseUint(portText, 10, 16)
		if !ok || err != nil || port == 0 {
			return traceConfig{}, errors.New("TOKENSCOPE_ACCEPTANCE_PRICING_BASE only accepts http://127.0.0.1:<port>")
		}
		result.pricingBase = prefix + portText
	}
	if opener != nil {
		if *opener != "record" {
			return traceConfig{}, errors.New("TOKENSCOPE_ACCEPTANCE_OPENER only accepts record")
		}
		result.opener = true
	}
	return result, nil
}

func newTrace(cfg Config, pricing, opener *string) (*traceState, error) {
	resolved, err := resolveTraceConfig(cfg, pricing, opener)
	if err != nil {
		return nil, err
	}
	return loadTrace(cfg, resolved)
}

func loadTrace(cfg Config, resolved traceConfig) (*traceState, error) {
	state := &traceState{paths: cfg, config: resolved, start: time.Now()}
	tracePath, err := cfg.checkedDescendant(filepath.Join(cfg.Root, traceName))
	if err != nil {
		return nil, err
	}
	file, err := openTraceFile(tracePath, false)
	if errors.Is(err, fs.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return nil, err
	}
	text, err := io.ReadAll(file)
	if err := errors.Join(err, file.Close()); err != nil {
		return nil, err
	}
	if !utf8.Valid(text) {
		return nil, errors.New("existing acceptance trace is not complete UTF-8 JSONL")
	}
	if len(text) != 0 && text[len(text)-1] != '\n' {
		return nil, errors.New("已有验收追踪缺少末尾换行，不能追加")
	}
	if len(text) > 0 {
		for line := range strings.SplitSeq(string(text[:len(text)-1]), "\n") {
			var record map[string]json.RawMessage
			var next, elapsed *uint64
			if json.Unmarshal([]byte(line), &record) != nil ||
				json.Unmarshal(record["seq"], &next) != nil || next == nil ||
				json.Unmarshal(record["monotonic_ms"], &elapsed) != nil || elapsed == nil ||
				state.seq == math.MaxUint64 || *next != state.seq+1 || *elapsed < state.offset {
				return nil, errors.New("invalid sequence or monotonic time in existing acceptance trace")
			}
			state.seq, state.offset = *next, *elapsed
		}
	}
	state.offset = addSaturating(state.offset, 1)
	return state, nil
}

// BootstrapTrace freezes the validated root and the trace-only configuration.
func BootstrapTrace(cfg Config) error {
	bootstrapTraceMu.Lock()
	defer bootstrapTraceMu.Unlock()
	resolved, err := resolveTraceConfig(cfg, envValue("TOKENSCOPE_ACCEPTANCE_PRICING_BASE"), envValue("TOKENSCOPE_ACCEPTANCE_OPENER"))
	if err != nil {
		return err
	}
	if existing := activeTrace.Load(); existing != nil {
		if existing.config != resolved {
			return errors.New("acceptance trace configuration has already been frozen")
		}
		return nil
	}
	state, err := loadTrace(cfg, resolved)
	if err != nil {
		return err
	}
	activeTrace.Store(state)
	return nil
}

func addSaturating(a, b uint64) uint64 {
	if a > math.MaxUint64-b {
		return math.MaxUint64
	}
	return a + b
}

func Record(event string, fields map[string]any) error {
	if state := activeTrace.Load(); state != nil {
		return state.record(event, fields)
	}
	return nil
}

func (s *traceState) record(event string, fields map[string]any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seq == math.MaxUint64 {
		return errors.New("acceptance trace sequence exhausted")
	}
	data := make(map[string]any, len(fields)+4)
	maps.Copy(data, fields)
	data["seq"] = s.seq + 1
	data["monotonic_ms"] = addSaturating(s.offset, uint64(time.Since(s.start).Milliseconds()))
	data["utc"] = time.Now().UTC().Format(time.RFC3339Nano)
	data["event"] = event
	line, err := json.Marshal(data)
	if err != nil {
		return err
	}
	path, err := s.paths.checkedDescendant(filepath.Join(s.config.root, traceName))
	if err != nil {
		return err
	}
	file, err := openTraceFile(path, true)
	if err != nil {
		return err
	}
	_, err = file.Write(append(line, '\n'))
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	s.seq++
	return nil
}

func RecordPath(event, path string, fields map[string]any) error {
	if state := activeTrace.Load(); state != nil {
		return state.recordPath(event, path, fields)
	}
	return nil
}

func (s *traceState) recordPath(event, path string, fields map[string]any) error {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	absolute, err = cleanPath(absolute)
	if err != nil {
		return err
	}
	detail := make(map[string]any, len(fields)+1)
	maps.Copy(detail, fields)
	detail["path"] = absolute
	if !contains(s.config.root, absolute, runtime.GOOS == "windows") {
		// Preserve the attempted-path diagnostic without resolving or opening
		// any path outside the fixture.
		return errors.Join(s.record(event, detail), fmt.Errorf("trace path is outside the acceptance root: %s", absolute))
	}
	resolved, err := s.paths.checkedDescendant(absolute)
	if err != nil {
		return err
	}
	detail["path"] = resolved
	return s.record(event, detail)
}

func ConsentSaved(path string) error {
	if state := activeTrace.Load(); state != nil {
		return state.consentSaved(path)
	}
	return nil
}

func (s *traceState) consentSaved(path string) error {
	path, err := s.paths.checkedDescendant(path)
	if err != nil {
		return err
	}
	file, err := openTraceFile(path, false)
	if err != nil {
		return err
	}
	bytes, err := io.ReadAll(file)
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	hash := fnv.New64a()
	_, _ = hash.Write(bytes)
	return s.record("consent_saved", map[string]any{
		"path":               path,
		"settings_bytes_hex": hex.EncodeToString(bytes),
		"settings_hash":      map[string]string{"algorithm": "fnv1a64", "value": fmt.Sprintf("%016x", hash.Sum64())},
	})
}

func RecordOpener(path string) (bool, error) {
	state := activeTrace.Load()
	if state == nil {
		return false, errors.New("acceptance opener requires trace bootstrap")
	}
	if !state.config.opener {
		return false, nil
	}
	path, err := state.paths.checkedDescendant(path)
	if err != nil {
		return false, err
	}
	file, err := openTraceFile(path, false)
	if err != nil {
		return false, err
	}
	if err := file.Close(); err != nil {
		return false, err
	}
	if err := state.record("opener", map[string]any{"path": path}); err != nil {
		return false, err
	}
	return true, nil
}

func PricingURL(_ string, endpoint string) (string, error) {
	state := activeTrace.Load()
	if state == nil {
		return "", errors.New("acceptance pricing requires trace bootstrap")
	}
	return state.pricingURL(endpoint)
}

func (s *traceState) pricingURL(endpoint string) (string, error) {
	if endpoint != "/modelsdev/api.json" && endpoint != "/openrouter/api/v1/models" {
		return "", errors.New("unknown acceptance pricing endpoint")
	}
	if s.config.pricingBase == "" {
		return "", errors.New("acceptance pricing requires a configured loopback base; no public fallback")
	}
	return s.config.pricingBase + endpoint, nil
}
