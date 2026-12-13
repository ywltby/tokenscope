// Package workbuddy reads the domestic and international WorkBuddy transcripts.
package workbuddy

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelid"
	"github.com/ywltby/tokenscope/internal/core/source"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/core/source/projectpath"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

// ParseRevision invalidates transcripts previously cached after a model rejection.
const ParseRevision = "workbuddy-model-v1"

// Options binds the application identity and the already resolved projects
// root. Default and manually configured roots are selected by discovery.
type Options struct {
	App          model.AgentKind
	ProjectsRoot string
}

func (o Options) checkApp() error {
	if o.App != model.WorkBuddy && o.App != model.WorkBuddyAI {
		return fmt.Errorf("应用 %s 不是 WorkBuddy 来源", o.App)
	}
	return nil
}

// Discover recursively discovers only JSONL files under this source's projects
// root. The caller supplies a shared ledger when arbitrating multiple sources.
func Discover(o Options, ledger *discovery.DirVisitLedger, acceptanceRoot string) discovery.WalkResult {
	if err := o.checkApp(); err != nil {
		return discovery.WalkResult{Diagnostics: []string{err.Error()}}
	}
	if acceptanceRoot == "" {
		// Missing roots are reported by the collection layer; don't emit a
		// second diagnostic. In acceptance, do not probe the unguarded path.
		if info, err := os.Stat(o.ProjectsRoot); err != nil || !info.IsDir() {
			return discovery.WalkResult{}
		}
	}
	walk := discovery.WalkJSONLGuarded(o.ProjectsRoot, o.App, ledger, acceptanceRoot)
	slices.Sort(walk.Files)
	return walk
}

// ParseFile opens a discovered transcript at the configured trust boundary,
// then delegates to the reader-only parser.
func ParseFile(path string, o Options, acceptanceRoot string) (source.FileParse, error) {
	if err := o.checkApp(); err != nil {
		return source.FileParse{}, err
	}
	r, err := source.OpenInput(path, acceptanceRoot)
	if err != nil {
		return source.FileParse{Stats: source.CollectStats{IOErrors: 1}}, err
	}
	defer r.Close()
	return Parse(r, path, o)
}

// Parse reads one transcript without cross-file deduplication. A read error
// invalidates the file rather than publishing the events read so far.
func Parse(r io.Reader, sourcePath string, o Options) (source.FileParse, error) {
	if err := o.checkApp(); err != nil {
		return source.FileParse{}, err
	}
	p := parser{
		app: o.App, path: sourcePath, fallback: slugOf(o.ProjectsRoot, sourcePath),
		sessions: make(map[string]*sessionContext),
	}
	err := source.ForEachLine(r, func(line string, lineNo uint64) error {
		if strings.TrimSpace(line) != "" {
			p.ingest(line, lineNo)
		}
		return nil
	})
	if err != nil {
		return source.FileParse{Stats: source.CollectStats{IOErrors: 1}}, err
	}
	p.out.Stats.Events = uint64(len(p.out.Events))
	return p.out, nil
}

type sessionContext struct {
	root    projectpath.ProjectRootTracker
	initial string
}

type parser struct {
	app            model.AgentKind
	path, fallback string
	sessions       map[string]*sessionContext
	out            source.FileParse
}

func (p *parser) ingest(line string, lineNo uint64) {
	stats := &p.out.Stats
	stats.LinesSeen++
	row, ok := decodeLine(line)
	if !ok {
		stats.BadLines++
		return
	}
	ctx := p.sessions[row.session]
	if cwd, ok := projectpath.Normalize(row.cwd); ok {
		if ctx == nil {
			ctx = &sessionContext{initial: cwd}
			p.sessions[row.session] = ctx
		}
		ctx.root.Observe(cwd)
	}
	// Status is not a separate gate. Observed incomplete rows carry no usage
	// or message ID, but a row with both pieces of evidence is still a fact.
	if row.rawUsage == nil || row.messageID == "" {
		return
	}
	var selectedModel string
	for _, raw := range [...]string{row.model, row.requestModel} {
		if strings.TrimSpace(modelid.IdentityKey(raw)) != "" {
			selectedModel = strings.TrimSpace(raw)
			break
		}
	}
	if selectedModel == "" {
		stats.SkippedNoModel++
		return
	}
	ms, ok := asU64(row.timestamp)
	if !ok {
		stats.BadLines++
		return
	}
	ts, err := timeutil.TimestampFromUnixMillis(ms)
	if err != nil {
		stats.BadLines++
		return
	}
	tokens, ok := row.rawUsage.counts()
	if !ok {
		stats.BadLines++
		return
	}
	event := model.UsageEvent{
		TS: ts, Agent: p.app, Model: selectedModel, SessionID: row.session,
		Project: p.fallback, RecordID: row.messageID, Line: lineNo, SourcePath: p.path,
		InputTokens: tokens.Input, OutputTokens: tokens.Output, CacheWriteTokens: tokens.CacheWrite, CacheReadTokens: tokens.CacheRead,
	}
	if ctx != nil {
		if root, ok := ctx.root.Root(); ok {
			event.Project = root
		}
		if cwd, ok := ctx.root.CWD(); ok {
			event.EventCWD = &cwd
		}
		event.SessionInitialCWD = &ctx.initial
	}
	if err := event.ValidateBuckets(); err != nil {
		stats.BadLines++
		return
	}
	p.out.Events = append(p.out.Events, event)
}

type rawUsage struct {
	prompt, output, cached, fallbackCached, cacheWrite json.RawMessage
}

func (u rawUsage) counts() (model.TokenCounts, bool) {
	prompt, ok := asU64(u.prompt)
	if !ok {
		return model.TokenCounts{}, false
	}
	output, ok := asU64(u.output)
	if !ok {
		return model.TokenCounts{}, false
	}
	cached := u.cached
	if absent(cached) {
		cached = u.fallbackCached
	}
	read, ok := optionalU64(cached)
	if !ok || read > prompt {
		return model.TokenCounts{}, false
	}
	write, ok := optionalU64(u.cacheWrite)
	if !ok {
		return model.TokenCounts{}, false
	}
	return model.TokenCounts{Input: prompt - read, Output: output, CacheRead: read, CacheWrite: write}, true
}

func asU64(raw json.RawMessage) (uint64, bool) {
	value, err := strconv.ParseUint(string(raw), 10, 64)
	return value, err == nil
}

func optionalU64(raw json.RawMessage) (uint64, bool) {
	if absent(raw) {
		return 0, true
	}
	return asU64(raw)
}

func slugOf(root, path string) string {
	const rootLabel = "(根目录)"
	parent := filepath.Dir(path)
	if parent == "." {
		return rootLabel
	}
	root = filepath.Clean(root)
	parentVolume := filepath.VolumeName(parent)
	rootVolume := filepath.VolumeName(root)
	// Host Path::strip_prefix is component-based and lexical. In particular
	// the names of non-volume Windows components are case-sensitive here.
	if rootVolume != parentVolume &&
		!(len(rootVolume) == 2 && len(parentVolume) == 2 && strings.EqualFold(rootVolume, parentVolume)) {
		return parent
	}
	if filepath.IsAbs(root) != filepath.IsAbs(parent) {
		return parent
	}
	parentParts := pathParts(parent[len(parentVolume):])
	rootParts := pathParts(root[len(rootVolume):])
	if len(rootParts) > len(parentParts) || !slices.Equal(rootParts, parentParts[:len(rootParts)]) {
		return parent
	}
	relative := parentParts[len(rootParts):]
	if len(relative) == 0 {
		return rootLabel
	}
	return filepath.Join(relative...)
}

func pathParts(path string) []string {
	if path == "." {
		return nil
	}
	return strings.FieldsFunc(path, func(r rune) bool {
		return r < 128 && os.IsPathSeparator(byte(r))
	})
}
