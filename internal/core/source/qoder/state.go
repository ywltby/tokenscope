package qoder

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/fsutil"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
)

const maxStateBytes = 8 << 20

// TokenUsage is the four-counter tuple stored by the Qoder worker runtime.
// InputTokens follows OpenAI semantics and includes CacheReadInputTokens.
type TokenUsage struct {
	InputTokens              uint64 `json:"input_tokens"`
	CacheCreationInputTokens uint64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     uint64 `json:"cache_read_input_tokens"`
	OutputTokens             uint64 `json:"output_tokens"`
}

// NormalizedBuckets converts Qoder's input counter into TokenScope's mutually
// exclusive buckets by moving cache reads out of input (floored at zero).
func (u TokenUsage) NormalizedBuckets() (model.TokenCounts, error) {
	input := uint64(0)
	if u.InputTokens > u.CacheReadInputTokens {
		input = u.InputTokens - u.CacheReadInputTokens
	}
	counts := model.TokenCounts{
		Input:      input,
		Output:     u.OutputTokens,
		CacheWrite: u.CacheCreationInputTokens,
		CacheRead:  u.CacheReadInputTokens,
	}
	event := model.UsageEvent{
		InputTokens:      counts.Input,
		OutputTokens:     counts.Output,
		CacheWriteTokens: counts.CacheWrite,
		CacheReadTokens:  counts.CacheRead,
	}
	if err := event.ValidateBuckets(); err != nil {
		return model.TokenCounts{}, err
	}
	return counts, nil
}

// Ledger is the decrypted usage segment. Latest is the most recent request
// usage; Total is the main-chain cumulative ledger (subagents are excluded).
// Credits is preserved verbatim and is never treated as a token count.
type Ledger struct {
	UpdatedAt       time.Time
	Latest          TokenUsage
	LatestRequestID string
	Total           TokenUsage
	Credits         json.RawMessage
}

// Session is one decrypted state.json usage ledger.
type Session struct {
	App            App
	StatePath      string
	TranscriptPath string
	SessionID      string
	ProjectRoot    string
	Revision       int64
	CreatedAt      time.Time
	UpdatedAt      time.Time
	SegmentKey     string
	Usage          Ledger
}

// SessionFailure records a session whose usage could not be established. The
// caller must surface these as unknown rather than zero usage.
type SessionFailure struct {
	StatePath string
	Err       error
}

// Collection is the result of scanning one app's projects directory.
type Collection struct {
	Sessions []Session
	Failures []SessionFailure
}

type stateDocument struct {
	SessionID            string                     `json:"sessionId"`
	Revision             int64                      `json:"revision"`
	CreatedAt            string                     `json:"createdAt"`
	UpdatedAt            string                     `json:"updatedAt"`
	Data                 json.RawMessage            `json:"data"`
	WorkspaceDirectories []string                   `json:"workspaceDirectories"`
	Items                map[string]json.RawMessage `json:"items"`
}

type stateItem struct {
	C *string `json:"c"`
	U *string `json:"u"`
	N *string `json:"n"`
	P *string `json:"p"`
	T *string `json:"t"`
}

type ledgerPayload struct {
	UpdatedAt       *string         `json:"updatedAt"`
	Latest          *TokenUsage     `json:"latest"`
	LatestRequestID *string         `json:"latestRequestId"`
	Total           *TokenUsage     `json:"total"`
	Credits         json.RawMessage `json:"credits"`
}

// DecryptSessionState decrypts the usage segment of one state.json. When
// projectRoot is empty, the sibling transcript's workspace directories and cwd
// fields are tried until GCM authentication succeeds. A nil keys respects the
// context's key ring or isolation scope.
func DecryptSessionState(ctx context.Context, app App, statePath, projectRoot string, keys *KeyRing) (Session, error) {
	return DecryptSessionFile(ctx, app, statePath, projectRoot, acceptanceRootFromContext(ctx), keys)
}

// DecryptSessionFile decrypts one state.json while enforcing acceptanceRoot constraints
// on both state.json and its sibling transcript.
func DecryptSessionFile(ctx context.Context, app App, statePath, projectRoot, acceptanceRoot string, keys *KeyRing) (Session, error) {
	if err := app.validate(); err != nil {
		return Session{}, err
	}
	if keys == nil {
		scope := LocalInstallation
		if strings.TrimSpace(acceptanceRoot) != "" {
			scope = AcceptanceFixture
		}
		var err error
		keys, err = PrepareKeyRing(ctx, app, scope, acceptanceRoot)
		if err != nil {
			return Session{}, err
		}
	}
	doc, err := loadStateDocument(statePath, acceptanceRoot)
	if err != nil {
		return Session{}, err
	}
	createdAt, err := parseOptionalTime(doc.CreatedAt)
	if err != nil {
		return Session{}, fmt.Errorf("%w: createdAt: %w", ErrMalformedState, err)
	}
	updatedAt, err := parseOptionalTime(doc.UpdatedAt)
	if err != nil {
		return Session{}, fmt.Errorf("%w: updatedAt: %w", ErrMalformedState, err)
	}
	base := Session{
		App:            app,
		StatePath:      statePath,
		TranscriptPath: transcriptPath(statePath),
		SessionID:      doc.SessionID,
		Revision:       doc.Revision,
		CreatedAt:      createdAt,
		UpdatedAt:      updatedAt,
	}
	if strings.TrimSpace(projectRoot) != "" {
		return decryptDocument(ctx, base, doc, projectRoot, keys)
	}

	var lastErr error
	tried := make(map[string]bool)
	try := func(raw string) (Session, bool, error) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return Session{}, false, nil
		}
		normalized, err := NormalizeProjectRoot(raw)
		if err != nil {
			return Session{}, false, nil
		}
		if tried[normalized] {
			return Session{}, false, nil
		}
		tried[normalized] = true
		session, err := decryptDocument(ctx, base, doc, raw, keys)
		if err == nil {
			return session, true, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return Session{}, false, ctxErr
		}
		lastErr = err
		return Session{}, false, nil
	}
	for _, directory := range doc.WorkspaceDirectories {
		if session, ok, err := try(directory); err != nil || ok {
			return session, err
		}
	}

	stop := errors.New("project root found")
	var found Session
	transcript := base.TranscriptPath
	info, statErr := fsutil.InspectNoFollow(transcript)
	if statErr == nil && !info.Reparse && !info.IsDir && (acceptanceRoot == "" || info.Links <= 1) {
		file, err := source.OpenInput(transcript, acceptanceRoot)
		if err != nil {
			return Session{}, err
		}
		defer file.Close()
		scanErr := source.ForEachLine(file, func(line string, _ uint64) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			var meta struct {
				CWD         string   `json:"cwd"`
				Directories []string `json:"directories"`
			}
			if json.Unmarshal([]byte(line), &meta) != nil {
				return nil
			}
			for _, directory := range meta.Directories {
				if session, ok, err := try(directory); err != nil {
					return err
				} else if ok {
					found = session
					return stop
				}
			}
			if session, ok, err := try(meta.CWD); err != nil {
				return err
			} else if ok {
				found = session
				return stop
			}
			return nil
		})
		if scanErr != nil && !errors.Is(scanErr, stop) {
			return Session{}, scanErr
		}
		if errors.Is(scanErr, stop) {
			return found, nil
		}
	}
	if lastErr == nil {
		return Session{}, ErrProjectRootUnavailable
	}
	return Session{}, lastErr
}

// ReadAppUsage scans <projectsRoot>/<project>/<session>/state.json for one app.
// A missing projects directory yields an empty collection. Per-session errors
// are returned as failures so callers never convert unknown usage to zero.
func ReadAppUsage(ctx context.Context, app App, projectsRoot string, keys *KeyRing) (Collection, error) {
	if err := app.validate(); err != nil {
		return Collection{}, err
	}
	acceptanceRoot := acceptanceRootFromContext(ctx)
	if projectsRoot == "" {
		var err error
		projectsRoot, err = DefaultProjectsRoot("", app)
		if err != nil {
			return Collection{}, err
		}
	}
	if keys == nil {
		scope := LocalInstallation
		if strings.TrimSpace(acceptanceRoot) != "" {
			scope = AcceptanceFixture
		}
		var err error
		keys, err = PrepareKeyRing(ctx, app, scope, acceptanceRoot)
		if err != nil {
			return Collection{}, err
		}
	}
	discovered, err := Discover(app, projectsRoot, discovery.NewDirVisitLedger(false), acceptanceRoot)
	if err != nil {
		return Collection{}, err
	}
	var result Collection
	for _, statePath := range discovered.Files {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		session, decErr := DecryptSessionFile(ctx, app, statePath, "", acceptanceRoot, keys)
		if decErr != nil {
			result.Failures = append(result.Failures, SessionFailure{StatePath: statePath, Err: decErr})
			continue
		}
		result.Sessions = append(result.Sessions, session)
	}
	return result, nil
}

func loadStateDocument(path, acceptanceRoot string) (*stateDocument, error) {
	data, err := readBoundedFile(path, acceptanceRoot, maxStateBytes)
	if err != nil {
		return nil, err
	}
	var doc stateDocument
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrMalformedState, err)
	}
	if strings.TrimSpace(doc.SessionID) == "" || doc.Items == nil {
		return nil, ErrMalformedState
	}
	return &doc, nil
}

func decryptDocument(ctx context.Context, base Session, doc *stateDocument, projectRoot string, keys *KeyRing) (Session, error) {
	projectHash, err := ProjectHash(projectRoot)
	if err != nil {
		return Session{}, err
	}
	segmentKey, ledger, err := decryptUsageSegment(ctx, doc, projectHash, keys)
	if err != nil {
		return Session{}, err
	}
	base.ProjectRoot = projectRoot
	base.SegmentKey = segmentKey
	base.Usage = ledger
	return base, nil
}

func decryptUsageSegment(ctx context.Context, doc *stateDocument, projectHash string, keys *KeyRing) (string, Ledger, error) {
	names := make([]string, 0, len(doc.Items))
	for name := range doc.Items {
		names = append(names, name)
	}
	sort.Strings(names)

	var usageKeys []string
	var usage Ledger
	var itemErrs []error
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return "", Ledger{}, err
		}
		item, err := decodeStateItem(doc.Items[name])
		if err != nil {
			itemErrs = append(itemErrs, fmt.Errorf("段 %s: %w", name, err))
			continue
		}
		nonce, err := decodeBase64(*item.N)
		if err != nil {
			itemErrs = append(itemErrs, fmt.Errorf("段 %s nonce: %w", name, err))
			continue
		}
		payload, err := decodeBase64(*item.P)
		if err != nil {
			itemErrs = append(itemErrs, fmt.Errorf("段 %s payload: %w", name, err))
			continue
		}
		tag, err := decodeBase64(*item.T)
		if err != nil {
			itemErrs = append(itemErrs, fmt.Errorf("段 %s tag: %w", name, err))
			continue
		}
		aad, err := sessionStateAAD(doc.SessionID, projectHash, name)
		if err != nil {
			return "", Ledger{}, err
		}
		plain, err := keys.open(ctx, nonce, payload, tag, aad)
		if err != nil {
			itemErrs = append(itemErrs, fmt.Errorf("段 %s: %w", name, err))
			continue
		}
		ledger, isUsage, err := parseUsageSegment(plain)
		if err != nil {
			itemErrs = append(itemErrs, fmt.Errorf("段 %s: %w", name, err))
			continue
		}
		if isUsage {
			usageKeys = append(usageKeys, name)
			usage = ledger
		}
	}
	if len(usageKeys) > 1 {
		return "", Ledger{}, fmt.Errorf("%w: %s", ErrAmbiguousUsage, strings.Join(usageKeys, ", "))
	}
	if len(usageKeys) == 1 {
		return usageKeys[0], usage, nil
	}
	if len(itemErrs) != 0 {
		return "", Ledger{}, fmt.Errorf("%w: %w", ErrDecryptionFailed, errors.Join(itemErrs...))
	}
	return "", Ledger{}, ErrUsageUnavailable
}

func decodeStateItem(raw json.RawMessage) (stateItem, error) {
	var item stateItem
	if err := json.Unmarshal(raw, &item); err != nil {
		return stateItem{}, err
	}
	if item.C == nil || item.U == nil || item.N == nil || item.P == nil || item.T == nil {
		return stateItem{}, ErrMalformedState
	}
	return item, nil
}

func decodeBase64(value string) ([]byte, error) {
	value = strings.TrimSpace(value)
	data, err := base64.StdEncoding.DecodeString(value)
	if err == nil {
		return data, nil
	}
	return base64.RawStdEncoding.DecodeString(value)
}

func sessionStateAAD(sessionID, projectHash, segmentKey string) ([]byte, error) {
	payload := struct {
		SessionID   string `json:"sessionId"`
		ProjectHash string `json:"projectHash"`
		SegmentKey  string `json:"segmentKey,omitempty"`
	}{
		SessionID:   sessionID,
		ProjectHash: projectHash,
		SegmentKey:  segmentKey,
	}
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(payload); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}

func parseUsageSegment(plain []byte) (Ledger, bool, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(plain, &raw); err != nil {
		return Ledger{}, false, fmt.Errorf("明文不是合法 JSON: %w", err)
	}
	latestRaw, hasLatest := raw["latest"]
	totalRaw, hasTotal := raw["total"]
	if !hasLatest || !hasTotal ||
		!bytes.HasPrefix(bytes.TrimSpace(latestRaw), []byte("{")) ||
		!bytes.HasPrefix(bytes.TrimSpace(totalRaw), []byte("{")) {
		return Ledger{}, false, nil
	}
	var payload ledgerPayload
	if err := json.Unmarshal(plain, &payload); err != nil {
		return Ledger{}, false, err
	}
	if payload.Latest == nil || payload.Total == nil {
		return Ledger{}, false, nil
	}
	ledger := Ledger{
		Latest: *payload.Latest,
		Total:  *payload.Total,
	}
	if payload.LatestRequestID != nil {
		ledger.LatestRequestID = *payload.LatestRequestID
	}
	if payload.Credits != nil {
		ledger.Credits = append(json.RawMessage(nil), payload.Credits...)
	}
	if payload.UpdatedAt != nil {
		updatedAt, err := parseOptionalTime(*payload.UpdatedAt)
		if err != nil {
			return Ledger{}, false, err
		}
		ledger.UpdatedAt = updatedAt
	}
	return ledger, true, nil
}

func parseOptionalTime(value string) (time.Time, error) {
	if strings.TrimSpace(value) == "" {
		return time.Time{}, nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}, err
	}
	return parsed.UTC(), nil
}

func transcriptPath(statePath string) string {
	sessionDir := filepath.Dir(filepath.Clean(statePath))
	return filepath.Join(filepath.Dir(sessionDir), filepath.Base(sessionDir)+".jsonl")
}
