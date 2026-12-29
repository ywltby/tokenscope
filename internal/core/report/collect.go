package report

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/core/cache"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelid"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/core/source"
	"github.com/ywltby/tokenscope/internal/core/source/antigravity"
	"github.com/ywltby/tokenscope/internal/core/source/antigravityide"
	"github.com/ywltby/tokenscope/internal/core/source/claude"
	"github.com/ywltby/tokenscope/internal/core/source/codebuddy"
	"github.com/ywltby/tokenscope/internal/core/source/codex"
	"github.com/ywltby/tokenscope/internal/core/source/deepseekharness"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/core/source/mimo"
	"github.com/ywltby/tokenscope/internal/core/source/opencode"
	"github.com/ywltby/tokenscope/internal/core/source/qoder"
	"github.com/ywltby/tokenscope/internal/core/source/workbuddy"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

const ParseRulesRevision = 7

type SourcePlan struct {
	Agent         model.AgentKind
	Root          string
	ClaudeMapping string
}

type SourceReport struct {
	Agent model.AgentKind     `json:"agent"`
	Stats source.CollectStats `json:"stats"`
}

type CollectionWarning struct {
	Agent     model.AgentKind
	Message   string
	discovery bool
	shared    warningOwners
}

type CollectionSnapshot struct {
	mimoFaults              []SourceFault
	mimoRuntimeRevision     uint64
	discoveryRows           []SourceStatus // transferred to the service before the snapshot is pinned
	zcodeFaults             []SourceFault
	zcodeRuntimeRevision    uint64
	qoderFaults             []SourceFault
	qoderRuntimeRevision    uint64
	qoderCNFaults           []SourceFault
	qoderCNRuntimeRevision  uint64
	openCodeFaults          []SourceFault
	openCodeRuntimeRevision uint64
	Generation              uint64
	RetryRequired           bool
	Changed                 bool
	Sources                 []SourceReport
	Warnings                []CollectionWarning
	Pricing                 *pricing.Pricing
	PricingRevision         string
	SourceFingerprint       string
}

func (c *CollectionSnapshot) warningMessages(agent *model.AgentKind) ([]string, []warningOwners) {
	result := []string{}
	var sources []warningOwners
	for _, w := range c.Warnings {
		if agent != nil && w.Agent != "" && w.Agent != *agent {
			continue
		}
		owners := w.shared
		if w.discovery {
			owners.add(w.Agent)
		}
		// Shared conflicts remain global in the query. The view needs
		// their participants only when live status is available.
		if owners != (warningOwners{}) {
			if sources == nil {
				sources = make([]warningOwners, len(c.Warnings))
			}
			sources[len(result)] = owners
		}
		result = append(result, w.Message)
	}
	return result, sources
}

type sourceClaims struct {
	Resolved    discovery.ResolvedSources
	Attribution SourceFileAttribution
	Diagnostics [][]string
}

func resolvedSources(opts SummaryOptions) discovery.ResolvedSources {
	if opts.SourcePlans == nil {
		if opts.Discovery == nil {
			return discovery.ResolvedSources{}
		}
		c := *opts.Discovery
		c.DataDir = opts.DataDir
		return discovery.Resolve(c, opts.Settings)
	}
	var result discovery.ResolvedSources
	for _, p := range opts.SourcePlans {
		if p.Agent == model.AntigravityIDE && !opts.Settings.SourceConfig(p.Agent).Enabled {
			continue
		}
		state, display := discovery.Missing, p.Root
		key := p.Root
		enabled := true
		if p.Agent == model.DeepSeekHarness || isQoderAgent(p.Agent) {
			enabled = opts.Settings.SourceConfig(p.Agent).Enabled
		}
		if p.Agent == model.ZCode || p.Agent == model.MiMo || p.Agent == model.OpenCode {
			enabled = opts.Settings.SourceConfig(p.Agent).Enabled
			guard := discovery.Context{DataDir: opts.DataDir}
			if opts.Discovery != nil {
				guard.Home = opts.Discovery.Home
			}
			switch {
			case !enabled:
			case guard.BlocksDatabasePath(p.Root):
				state = discovery.NoPermission
			default:
				probe := discovery.ProbeDatabaseFile(p.Root, opts.AcceptanceRoot)
				state = probe.State
				if probe.Canonical != "" {
					key = probe.Canonical
				}
			}
		} else if enabled && sourceIsDir(p.Root, opts.AcceptanceRoot) {
			state = discovery.Ready
			if opts.AcceptanceRoot != "" {
				if scoped, err := discovery.ScopedPath(p.Root, opts.AcceptanceRoot); err == nil {
					key = scoped
				}
			} else {
				key = normalizePath(p.Root)
			}
		}
		result.Roots = append(result.Roots, discovery.ResolvedRoot{
			App: p.Agent, DisplayPath: display, IdentityKey: key, IdentityConfirmed: state == discovery.Ready, State: state,
			EffectiveEnabled: enabled, MappingPath: p.ClaudeMapping, Origins: []discovery.RootOrigin{{Kind: discovery.ManualOrigin, ConfigPath: p.Root, Enabled: enabled}},
		})
	}
	discovery.MarkDatabaseOwnership(result.Roots)
	return result
}

func listSourceClaims(ctx context.Context, resolved discovery.ResolvedSources, acceptanceRoot string) (sourceClaims, error) {
	stage := sourceClaims{Resolved: resolved, Diagnostics: make([][]string, len(resolved.Roots))}
	order := make([]int, len(resolved.Roots))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool {
		a, b := resolved.Roots[order[i]], resolved.Roots[order[j]]
		if a.App != b.App {
			return a.App < b.App
		}
		return strings.ToLower(a.DiscoveryPath()) < strings.ToLower(b.DiscoveryPath())
	})
	ledger := discovery.NewDirVisitLedger(true)
	var claims []SourceFileClaim
	sqliteRoots := make(map[int]bool)
	for _, i := range order {
		if err := ctx.Err(); err != nil {
			return sourceClaims{}, err
		}
		r := resolved.Roots[i]
		if !r.SelectedForCollection() {
			continue
		}
		root := r.DiscoveryPath()
		if err := acceptance.RecordPath("source_root_read", root, map[string]any{"agent": r.App.String()}); err != nil {
			return sourceClaims{}, err
		}
		var walk discovery.WalkResult
		switch r.App {
		case model.DeepSeekHarness:
			walk.Files, sqliteRoots[i], walk.Diagnostics = deepseekharness.Discover(root, acceptanceRoot)
		case model.ZCode, model.MiMo, model.OpenCode:
			walk.Files = []string{root}
		case model.ClaudeCode:
			walk = claude.Discover(root, ledger, acceptanceRoot)
		case model.Codex:
			walk = codex.Discover([]string{root}, ledger, acceptanceRoot)
		case model.WorkBuddy, model.WorkBuddyAI:
			walk = workbuddy.Discover(workbuddy.Options{App: r.App, ProjectsRoot: root}, ledger, acceptanceRoot)
		case model.AntigravityCLI:
			walk = antigravity.NewAdapter(root, acceptanceRoot, nil).Discover(ledger)
		case model.AntigravityIDE:
			walk.Files, walk.Diagnostics = antigravityide.Discover(root)
		case model.CodeBuddyCLI:
			walk = codebuddy.Discover(root, ledger, acceptanceRoot)
		case model.Qoder, model.QoderCN:
			if qapp, qerr := qoder.AppFromAgent(r.App); qerr == nil {
				qres, derr := qoder.Discover(qapp, root, ledger, acceptanceRoot)
				walk.Files, walk.Diagnostics = qres.Files, qres.Diagnostics
				if derr != nil {
					walk.Diagnostics = append(walk.Diagnostics, derr.Error())
				}
			}
		}
		stage.Diagnostics[i] = append(stage.Diagnostics[i], walk.Diagnostics...)
		for _, path := range walk.Files {
			key := path
			if r.App == model.ZCode || r.App == model.MiMo || r.App == model.OpenCode || isQoderAgent(r.App) {
				key = filepath.Clean(path)
			} else if acceptanceRoot != "" {
				scoped, err := discovery.ScopedPath(path, acceptanceRoot)
				if err != nil {
					stage.Diagnostics[i] = append(stage.Diagnostics[i], fmt.Sprintf("验收来源隔离检查失败 %s：%v", path, err))
					continue
				}
				key = scoped
			} else {
				key = normalizePath(path)
			}
			claims = append(claims, SourceFileClaim{RootIndex: i, Path: path, Identity: strings.ToLower(key)})
		}
	}
	stage.Attribution = ArbitrateSourceClaims(resolved, claims)
	for i, o := range stage.Attribution.Observations {
		stage.Attribution.Observations[i].DSHSQLite = sqliteRoots[o.RootIndex]
	}
	return stage, nil
}

func SourceStatuses(ctx context.Context, opts SummaryOptions) ([]SourceStatus, error) {
	opts, err := opts.withSourceScope()
	if err != nil {
		return nil, err
	}
	stage, err := listSourceClaims(ctx, resolvedSources(opts), opts.AcceptanceRoot)
	if err != nil {
		return nil, err
	}
	return BuildSourceStatuses(opts.Settings, stage.Resolved, stage.Attribution.Observations), nil
}

type fileStamp struct {
	size           uint64
	mtime          int64
	subMillisecond int
	valid          bool
}

func stampFile(path string, row discovery.ResolvedRoot, acceptanceRoot string) fileStamp {
	var info os.FileInfo
	var err error
	if row.App == model.CodeBuddyCLI || row.App == model.DeepSeekHarness {
		open := codebuddy.OpenInput
		if row.App == model.DeepSeekHarness {
			open = deepseekharness.OpenInput
		}
		f, openErr := open(path, row.DiscoveryPath(), acceptanceRoot)
		if openErr != nil {
			return fileStamp{}
		}
		defer f.Close()
		info, err = f.Stat()
	} else if acceptanceRoot != "" {
		f, openErr := discovery.OpenAcceptanceInput(path, acceptanceRoot)
		if openErr != nil {
			return fileStamp{}
		}
		defer f.Close()
		info, err = f.Stat()
	} else {
		info, err = os.Stat(path)
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() < 0 || info.ModTime().UnixMilli() < 0 {
		return fileStamp{}
	}
	stamp := fileStamp{size: uint64(info.Size()), mtime: info.ModTime().UnixMilli(), valid: true}
	if row.App == model.CodeBuddyCLI || row.App == model.Codex || row.App == model.DeepSeekHarness {
		stamp.subMillisecond = info.ModTime().Nanosecond() % 1_000_000
	}
	return stamp
}

func (s fileStamp) fingerprint(digest string) string {
	if !s.valid {
		return ""
	}
	text := strconv.FormatUint(s.size, 10) + ":" + strconv.FormatInt(s.mtime, 10)
	if s.subMillisecond != 0 {
		text += "." + strconv.Itoa(s.subMillisecond)
	}
	if digest != "" {
		text += ":" + digest
	}
	return text
}

type frozenAGFile struct {
	candidates *antigravity.NativeCandidates
	project    antigravity.NativeProjection
}

func parseFile(path string, row discovery.ResolvedRoot, root string, mapping *claude.ProjectMapping, ag *antigravity.Adapter) (source.FileParse, error) {
	if ag != nil {
		return ag.ParseFile(path)
	}
	if err := acceptance.RecordPath("source_file_read", path, map[string]any{"agent": row.App.String()}); err != nil {
		return source.FileParse{Stats: source.CollectStats{IOErrors: 1}}, err
	}
	if row.App == model.DeepSeekHarness {
		f, err := deepseekharness.OpenInput(path, row.DiscoveryPath(), root)
		if err != nil {
			return source.FileParse{Stats: source.CollectStats{IOErrors: 1}}, err
		}
		defer f.Close()
		return deepseekharness.Parse(f, path)
	}
	if row.App == model.CodeBuddyCLI {
		r, err := codebuddy.OpenInput(path, row.DiscoveryPath(), root)
		if err != nil {
			return source.FileParse{Stats: source.CollectStats{IOErrors: 1}}, err
		}
		defer r.Close()
		return codebuddy.Parse(r, path, row.DiscoveryPath())
	}
	r, err := source.OpenInput(path, root)
	if err != nil {
		return source.FileParse{Stats: source.CollectStats{IOErrors: 1}}, err
	}
	defer r.Close()
	switch row.App {
	case model.ClaudeCode:
		return claude.Parse(r, path, row.DiscoveryPath(), mapping)
	case model.Codex:
		return codex.Parse(r, path)
	case model.WorkBuddy, model.WorkBuddyAI:
		return workbuddy.Parse(r, path, workbuddy.Options{App: row.App, ProjectsRoot: row.DiscoveryPath()})
	default:
		return source.FileParse{}, fmt.Errorf("不支持的采集来源 %s", row.App)
	}
}

func calcSourceStats(s source.CollectStats) history.SourceCollectStats {
	return history.SourceCollectStats{LinesSeen: s.LinesSeen, BadLines: s.BadLines, SkippedSidechain: s.SkippedSidechain,
		SkippedSynthetic: s.SkippedSynthetic, SkippedZeroUsage: s.SkippedZeroUsage, SkippedNoModel: s.SkippedNoModel,
		IgnoredTokenUsageRecord: s.IgnoredTokenUsageRecord, Events: s.Events}
}

func cachedSourceStats(s history.SourceCollectStats) source.CollectStats {
	return source.CollectStats{LinesSeen: s.LinesSeen, BadLines: s.BadLines, SkippedSidechain: s.SkippedSidechain,
		SkippedSynthetic: s.SkippedSynthetic, SkippedZeroUsage: s.SkippedZeroUsage, SkippedNoModel: s.SkippedNoModel,
		IgnoredTokenUsageRecord: s.IgnoredTokenUsageRecord, Events: s.Events}
}

func sourceDisplayName(a model.AgentKind) string {
	switch a {
	case model.DeepSeekHarness:
		return "DeepSeek Harness"
	case model.MiMo:
		return "Xiaomi MiMo"
	case model.ZCode:
		return "ZCode"
	case model.ClaudeCode:
		return "Claude"
	case model.Codex:
		return "Codex"
	case model.WorkBuddy:
		return "WorkBuddy"
	case model.WorkBuddyAI:
		return "WorkBuddy AI"
	case model.AntigravityCLI:
		return "Antigravity CLI"
	case model.AntigravityIDE:
		return model.AntigravityIDEName
	case model.CodeBuddyCLI:
		return "CodeBuddy CLI"
	case model.Qoder:
		return "Qoder"
	case model.QoderCN:
		return "Qoder CN"
	case model.OpenCode:
		return "OpenCode"
	default:
		return a.String()
	}
}

func includeAgent(filter *model.AgentKind, agent model.AgentKind) bool {
	return filter == nil || *filter == agent
}

func hashCollectionPart(h hash.Hash, s string) {
	var length [8]byte
	binary.LittleEndian.PutUint64(length[:], uint64(len(s)))
	_, _ = h.Write(length[:])
	_, _ = h.Write([]byte(s))
}

func hashCollectionFile(h hash.Hash, path, fingerprint, revision string) {
	hashCollectionPart(h, path)
	hashCollectionPart(h, fingerprint)
	hashCollectionPart(h, revision)
}

func collectSources(ctx context.Context, db *history.DB, opts SummaryOptions, prices pricing.LoadOutcome, now time.Time) (*CollectionSnapshot, error) {
	return collectWithFileStamps(ctx, db, opts, prices, now, stampFile)
}

func collectWithFileStamps(ctx context.Context, db *history.DB, opts SummaryOptions, prices pricing.LoadOutcome, now time.Time,
	stamp func(string, discovery.ResolvedRoot, string) fileStamp) (*CollectionSnapshot, error) {
	out := &CollectionSnapshot{Pricing: prices.Pricing, PricingRevision: prices.Signature, Sources: []SourceReport{}, Warnings: []CollectionWarning{}}
	warn := func(agent model.AgentKind, s string) {
		out.Warnings = append(out.Warnings, CollectionWarning{Agent: agent, Message: s})
	}
	for _, w := range prices.Warnings() {
		warn("", w)
	}
	stage, err := listSourceClaims(ctx, resolvedSources(opts), opts.AcceptanceRoot)
	if err != nil {
		return nil, err
	}
	out.discoveryRows = sourceStatusesFor(opts.Settings, stage.Resolved, stage.Attribution.Observations, opts.Agent)
	out.Warnings = append(out.Warnings, rootConflictWarnings(stage.Resolved.Roots)...)
	for i, w := range stage.Attribution.Warnings {
		out.Warnings = append(out.Warnings, CollectionWarning{Message: w, shared: stage.Attribution.warningOwners[i]})
	}
	knownRows, err := db.SourceFiles(ctx)
	if err != nil {
		return nil, err
	}
	known := make(map[history.SourceFileKey]history.StoredSourceFile, len(knownRows))
	for _, k := range knownRows {
		known[k.Key] = k
	}
	var selectedAG []string
	for _, row := range stage.Resolved.Roots {
		if row.App == model.AntigravityCLI && row.SelectedForCollection() && row.IdentityConfirmed {
			selectedAG = append(selectedAG, row.DiscoveryPath())
		}
	}
	var events []model.UsageEvent
	type cachedFile struct {
		path, key string
		row       discovery.ResolvedRoot
		mapping   *claude.ProjectMapping
		stamp     fileStamp
	}
	var cachedClaude, cachedWorkBuddy []cachedFile
	// Revisit old marked files once. Their previous checkpoint could
	// hide unresolved evidence after the terminal file was disabled.
	const ambiguousWorkBuddy = "|unit-separator-v2"
	recheckWorkBuddy := make(map[model.AgentKind]bool)
	var quotaPairs []history.CodexQuotaPair
	var unresolvedQuota bool
	var retractions []history.EventRetraction
	var registrations []history.SourceFileRecord
	var missing []history.SourceFileKey
	var sourceOrder []model.AgentKind
	statsByAgent := make(map[model.AgentKind]source.CollectStats)
	agModels := make(map[string]antigravity.NativeProjection)
	digest := sha256.New()
	var mround miMoRound
	mround.batch.History = db
	for _, r := range stage.Resolved.Roots {
		if r.App == model.MiMo && r.SelectedForCollection() && includeAgent(opts.Agent, model.MiMo) {
			mround.generation, err = db.Generation(ctx)
			if err != nil {
				return nil, err
			}
			break
		}
	}
	ocEvents, ocBytes := opencode.MaxEvents, opencode.MaxBytes
	ocFiles := 0
	for i, r := range stage.Resolved.Roots {
		if r.App == model.OpenCode {
			ocFiles += len(stage.Attribution.FilesByRoot[i])
		}
	}
	zround := newZCodeRound(stage)
	if len(zround.files) != 0 && includeAgent(opts.Agent, model.ZCode) {
		zround.historyGeneration, err = db.Generation(ctx)
		if err != nil {
			return nil, err
		}
	}
	qoderAdapters := make(map[model.AgentKind]*qoder.Adapter)
	var ideCtx context.Context
	var ideUnavailable bool
	// Process replicas in a stable authority order before history adjudication.
	for _, i := range zround.order {
		row := stage.Resolved.Roots[i]
		if !row.SelectedForCollection() || !includeAgent(opts.Agent, row.App) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		root := row.DiscoveryPath()
		rootKey := strings.ToLower(root)
		hashCollectionPart(digest, row.App.String())
		hashCollectionPart(digest, rootKey)
		files := stage.Attribution.FilesByRoot[i]
		var mapping *claude.ProjectMapping
		var ag *antigravity.Adapter
		contextRev := fmt.Sprintf("%d|", ParseRulesRevision)
		if row.App == model.ClaudeCode {
			mapping = claude.LoadProjectMappingScoped(row.MappingPath, opts.AcceptanceRoot)
			contextRev += mapping.Revision() + "|claude-settings-v6"
		} else if row.App == model.AntigravityCLI {
			ag = antigravity.NewAdapter(root, opts.AcceptanceRoot, antigravity.LoadWorkspace(root, opts.AcceptanceRoot))
			contextRev += ag.ContextRevision()
			if diagnostic := ag.WorkspaceDiagnostic(); diagnostic != "" {
				warn(row.App, diagnostic)
			}
		} else if row.App == model.AntigravityIDE {
			contextRev += antigravityide.ParseRevision
		} else if row.App == model.CodeBuddyCLI {
			contextRev += codebuddy.ParseRevision
		} else if row.App == model.DeepSeekHarness {
			contextRev += deepseekharness.ParseRevision
		} else if row.App == model.Codex {
			contextRev += codex.ParseRevision
		} else if row.App == model.WorkBuddy || row.App == model.WorkBuddyAI {
			contextRev += workbuddy.ParseRevision
		} else if isQoderAgent(row.App) {
			contextRev += qoder.ParseRevision
		}
		hashCollectionPart(digest, contextRev)
		// Only tag a failed root already explained by a live discovery
		// fault. Keep walk errors within ready directories and all later
		// parsing/usage warnings independent of that fault.
		covered := discoveryCoversRoot(row, out.discoveryRows)
		for _, w := range stage.Diagnostics[i] {
			out.Warnings = append(out.Warnings, CollectionWarning{Agent: row.App, Message: w, discovery: covered})
		}
		if (row.App == model.AntigravityIDE || row.App == model.CodeBuddyCLI || row.App == model.DeepSeekHarness || isQoderAgent(row.App)) && len(stage.Diagnostics[i]) != 0 {
			out.RetryRequired = true
		}
		if len(files) == 0 && row.State != discovery.Ready && !sourceIsDir(root, opts.AcceptanceRoot) {
			out.Warnings = append(out.Warnings, CollectionWarning{Agent: row.App, discovery: covered,
				Message: fmt.Sprintf("%s 目录不存在：%s", sourceDisplayName(row.App), root)})
		}
		stats, seenAgent := statsByAgent[row.App]
		if !seenAgent {
			sourceOrder = append(sourceOrder, row.App)
		}
		stats.FilesScanned += uint64(len(files))
		if row.App == model.AntigravityIDE && len(files) > 0 && ideCtx == nil {
			if !ideUnavailable {
				ideCtx, err = prepareIDEReader(ctx, opts)
				if err != nil {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					out.Warnings = append(out.Warnings, CollectionWarning{Agent: row.App, Message: LegacyIDEUnavailable, discovery: true})
					ideUnavailable = true
				}
			}
			if ideUnavailable {
				out.RetryRequired = true
				stats.IOErrors += uint64(len(files))
				statsByAgent[row.App] = stats
				continue
			}
		}
		seen := make(map[string]bool, len(files))
		for _, path := range files {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			var keyPath string
			if row.App == model.ZCode || row.App == model.MiMo || row.App == model.OpenCode || isQoderAgent(row.App) {
				keyPath = strings.ToLower(filepath.Clean(path))
			} else if opts.AcceptanceRoot != "" {
				guarded, err := discovery.ScopedPath(path, opts.AcceptanceRoot)
				if err != nil {
					warn(row.App, fmt.Sprintf("验收来源隔离检查失败 %s：%v", path, err))
					continue
				}
				keyPath = strings.ToLower(guarded)
			} else {
				keyPath = normalizePathKey(path)
			}
			seen[keyPath] = true
			key := history.SourceFileKey{App: row.App, Root: rootKey, Path: keyPath}
			if row.App == model.MiMo {
				mround.capture(ctx, row, key, path, opts.AcceptanceRoot, out)
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				hashCollectionPart(digest, keyPath)
				continue
			}
			if row.App == model.OpenCode {
				parsed, err := opencode.Read(ctx, path, opts.AcceptanceRoot, ocEvents, ocBytes)
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				hashCollectionPart(digest, keyPath)
				if err != nil {
					stats.IOErrors++
					out.RetryRequired = true
					kind := FaultOpenCodeRead
					if errors.Is(err, opencode.ErrLimit) {
						kind = FaultOpenCodeLimit
					}
					out.addOpenCodeFault(path, kind)
					continue
				}
				ocEvents -= len(parsed.Events)
				ocBytes -= parsed.StagedBytes
				stats.AddFile(parsed.FileParse)
				stats.DuplicatesDropped += parsed.Stats.DuplicatesDropped
				fp := *parsed.ContentSHA256
				hashCollectionFile(digest, keyPath, fp, opencode.ParseRevision)
				if parsed.Stats.BadLines != 0 {
					out.addOpenCodeFault(path, FaultOpenCodePartial)
				}
				if parsed.Unattributed {
					out.addOpenCodeFault(path, FaultOpenCodeCoverage)
				}
				old := known[key]
				if ocFiles == 1 && !opts.Refresh && old.State == "present" && old.ContextRevision == opencode.ParseRevision && old.Fingerprint == fp {
					continue
				}
				success := timeutil.FormatTimestampUTC(now)
				registrations = append(registrations, history.SourceFileRecord{Key: key, Fingerprint: fp, SizeBytes: parsed.SizeBytes, ContextRevision: opencode.ParseRevision, LastSuccessUTC: &success, Stats: calcSourceStats(parsed.Stats), OpenCodeCounters: parsed.Counters})
				events = append(events, parsed.Events...)
				continue
			}
			if row.App == model.ZCode {
				parsed, rec, parseErr := zround.read(ctx, path, key, known[key], opts, now)
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				stats.AddFile(parsed.FileParse)
				hashCollectionPart(digest, keyPath)
				if parseErr != nil {
					out.addZCodeFault(path, zcodeReadFault(parseErr), parseErr)
					continue
				}
				hashCollectionPart(digest, parsed.digest)
				if parsed.Stats.BadLines > 0 {
					out.addZCodeFault(path, FaultZCodePartial, nil)
				}
				out.RetryRequired = out.RetryRequired || parsed.Running
				if rec != nil {
					registrations = append(registrations, *rec)
				}
				events = append(events, parsed.Events...)
				continue
			}
			if isQoderAgent(row.App) {
				adapter := qoderAdapters[row.App]
				if adapter == nil {
					adapter, err = qoder.NewAdapter(row.App, opts.AcceptanceRoot)
					if err != nil {
						return nil, err
					}
					qoderAdapters[row.App] = adapter
				}
				old := known[key]
				var cached string
				if !opts.Refresh && old.State == "present" && old.ContextRevision == contextRev {
					cached = old.Fingerprint
				}
				parsed, parseErr := adapter.ParseFile(ctx, root, path, cached)
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				if parsed.Cached {
					parsed.Stats = cachedSourceStats(old.Stats)
				}
				stats.AddFile(parsed.FileParse)
				if parseErr != nil {
					out.RetryRequired = true
					out.addQoderFault(row.App, path, qoderReadFault(parseErr))
					continue
				}
				hashCollectionFile(digest, keyPath, parsed.Fingerprint, contextRev)
				if !parsed.Cached {
					success := timeutil.FormatTimestampUTC(now)
					registrations = append(registrations, history.SourceFileRecord{
						Key: key, Fingerprint: parsed.Fingerprint, SizeBytes: parsed.SizeBytes,
						MTimeMS: parsed.MTimeMS, ContextRevision: contextRev,
						LastSuccessUTC: &success, Stats: calcSourceStats(parsed.Stats),
					})
					for j := range parsed.Events {
						parsed.Events[j].SourcePath = keyPath
					}
					events = append(events, parsed.Events...)
				}
				continue
			}
			before := stamp(path, row, opts.AcceptanceRoot)
			rev, textHash := contextRev, ""
			var frozen frozenAGFile
			if ag != nil {
				frozen.candidates, _ = ag.ScanNativeCandidates(path)
				if frozen.candidates != nil {
					frozen.project = ag.NativeProjection(path, selectedAG, frozen.candidates, nil)
					textHash = frozen.candidates.Digest()
					rev += "|nm3:" + frozen.project.Revision
				} else {
					rev += "|nm3:unavailable"
				}
			}
			fp := before.fingerprint(textHash)
			old := known[key]
			cached := old.Fingerprint
			if row.App == model.Codex {
				cached = old.CodexContentStamp()
			}
			isWorkBuddy := row.App == model.WorkBuddy || row.App == model.WorkBuddyAI
			ambiguous := isWorkBuddy && old.ContextRevision == rev+ambiguousWorkBuddy
			if row.App != model.AntigravityIDE && !opts.Refresh && fp != "" && (ag == nil || textHash != "") && old.State == "present" && cached == fp && (old.ContextRevision == rev || ambiguous) {
				hashCollectionFile(digest, keyPath, old.Fingerprint, old.ContextRevision)
				if row.App == model.Codex && old.Diagnostic != nil && *old.Diagnostic == history.CodexQuotaDiagnostic {
					unresolvedQuota = true
				}
				if row.App == model.ClaudeCode {
					cachedClaude = append(cachedClaude, cachedFile{path, keyPath, row, mapping, before})
				} else if ambiguous {
					cachedWorkBuddy = append(cachedWorkBuddy, cachedFile{path, keyPath, row, nil, before})
				}
				stats.AddFile(source.FileParse{Stats: cachedSourceStats(old.Stats)})
				continue
			}
			var parsed source.FileParse
			var parseErr error
			if row.App == model.AntigravityIDE {
				if err := acceptance.RecordPath("source_file_read", path, map[string]any{"agent": row.App.String()}); err != nil {
					return nil, err
				}
				var saved string
				if !opts.Refresh && before.valid && old.State == "present" && old.ContextRevision == rev {
					if d, ok := strings.CutPrefix(cached, fp+":"); ok && len(d) == sha256.Size*2 {
						saved = d
					}
				}
				var hit bool
				parsed, hit, parseErr = readAntigravityIDEFile(ideCtx, path, saved)
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				if hit {
					hashCollectionFile(digest, keyPath, old.Fingerprint, old.ContextRevision)
					stats.AddFile(source.FileParse{Stats: cachedSourceStats(old.Stats)})
					continue
				}
			} else {
				parsed, parseErr = parseFile(path, row, opts.AcceptanceRoot, mapping, ag)
			}
			if parseErr != nil && parsed.Stats.IOErrors == 0 {
				parsed.Stats.IOErrors = 1
			}
			after := stamp(path, row, opts.AcceptanceRoot)
			stable := before.valid && after == before
			if row.App == model.AntigravityIDE && parsed.ContentSHA256 != nil {
				textHash = *parsed.ContentSHA256
				fp = before.fingerprint(textHash)
				for j := range parsed.Events {
					parsed.Events[j].SourcePath = keyPath
				}
			}
			if isWorkBuddy && len(parsed.Events) > 0 {
				recheckWorkBuddy[row.App] = true
				for _, event := range parsed.Events {
					if event.HasFingerprintSeparator() {
						rev += ambiguousWorkBuddy
						break
					}
				}
			}
			if row.App == model.Codex && parsed.ContentSHA256 != nil {
				// Use the bytes just parsed. Reusing the stored hash here could
				// turn a same-timestamp rewrite into authority to erase a request.
				textHash = *parsed.ContentSHA256
				fp = before.fingerprint(textHash)
			}
			hashCollectionFile(digest, keyPath, fp, rev)
			if ag != nil && stable && parsed.Stats.IOErrors == 0 {
				verified, err := ag.ContentFingerprint(path)
				if err != nil {
					parsed.Stats.IOErrors++
				}
				stable = err == nil && textHash != "" && parsed.ContentSHA256 != nil && verified == *parsed.ContentSHA256 && verified == textHash
				if stable {
					agModels[keyPath] = frozen.project
				}
			}
			stats.AddFile(parsed)
			switch {
			case errors.Is(parseErr, antigravityide.ErrUnsupportedInstallation):
				if !ideUnavailable {
					warn(row.App, LegacyIDEUnavailable)
					ideUnavailable = true
				}
			case row.App == model.AntigravityIDE && parsed.Stats.IOErrors > 0:
				warn(row.App, sourceDisplayName(row.App)+" 会话读取失败，本轮不采入该文件")
			case (ag != nil || row.App == model.CodeBuddyCLI || row.App == model.DeepSeekHarness) && parsed.Stats.IOErrors > 0:
				warn(row.App, sourceDisplayName(row.App)+" 转写读取失败，本轮不采入该文件")
			case parsed.Stats.IOErrors > 0:
				warn(row.App, fmt.Sprintf("%s 文件读取失败，将自动重试：%s", sourceDisplayName(row.App), path))
				out.RetryRequired = true
			case !stable:
				// A live log can grow while we parse it. Leave the checkpoint
				// untouched and retry on the next collection, without a banner.
				out.RetryRequired = true
				if !before.valid || !after.valid {
					warn(row.App, fmt.Sprintf("%s 文件状态读取失败，将自动重试：%s", sourceDisplayName(row.App), path))
				}
			case parsed.DSHDamaged || row.App == model.DeepSeekHarness && parsed.PendingTail && parsed.Stats.BadLines > 0:
				warn(row.App, fmt.Sprintf("DeepSeek Harness 会话含损坏记录，已保留受影响的历史用量并等待重试：%s", path))
				out.RetryRequired = true
			case parsed.PendingTail:
				// Keep complete observations, but do not cache an unfinished file.
				out.RetryRequired = true
			default:
				success := timeutil.FormatTimestampUTC(now)
				for _, pair := range parsed.CodexQuotaPairs {
					quotaPairs = append(quotaPairs, history.CodexQuotaPair{
						Record: nativeWrite(pair.Record), Count: nativeWrite(pair.Count), File: key,
					})
				}
				registrations = append(registrations, history.SourceFileRecord{Key: key, Fingerprint: after.fingerprint(textHash), SizeBytes: after.size,
					MTimeMS: after.mtime, ContextRevision: rev, LastSuccessUTC: &success, Stats: calcSourceStats(parsed.Stats),
					AntigravityIDEGroups: parsed.AntigravityIDEGroups})
			}
			requiresStable := row.App == model.DeepSeekHarness || ag != nil || row.App == model.CodeBuddyCLI || row.App == model.ClaudeCode || row.App == model.AntigravityIDE
			if requiresStable && (!stable || parsed.Stats.IOErrors != 0) {
				out.RetryRequired = true
			} else {
				if row.App == model.DeepSeekHarness {
					for j := range parsed.Events {
						parsed.Events[j].SourcePath = keyPath
					}
					for j := range parsed.DSHZeros {
						parsed.DSHZeros[j].SourcePath = keyPath
					}
					events = append(events, parsed.DSHZeros...)
				}
				events = append(events, parsed.Events...)
				for _, id := range parsed.Retractions {
					retractions = append(retractions, history.EventRetraction{App: row.App, StrongID: id, SourceFile: keyPath})
				}
			}
		}
		statsByAgent[row.App] = stats
		if len(stage.Diagnostics[i]) == 0 && (ag == nil || ag.WorkspaceDiagnostic() == "") && row.State == discovery.Ready {
			for _, previous := range knownRows {
				if k := previous.Key; k.App == row.App && k.Root == rootKey && !seen[k.Path] {
					missing = append(missing, k)
				}
			}
		}
	}
	// A newly discovered copy may contain only an old streaming value.
	// Recheck related messages in enabled, unchanged files before grouping.
	// Their file statistics and checkpoint have already been counted.
	if len(cachedClaude) > 0 && len(events) > 0 {
		companions, err := db.ClaudeCompanions(ctx, events)
		if err != nil {
			return nil, err
		}
		for _, f := range cachedClaude {
			ids := companions[f.key]
			if len(ids) == 0 {
				continue
			}
			parsed, err := parseFile(f.path, f.row, opts.AcceptanceRoot, f.mapping, nil)
			if err != nil || parsed.Stats.IOErrors != 0 || stamp(f.path, f.row, opts.AcceptanceRoot) != f.stamp {
				warn(model.ClaudeCode, "Claude Code 的相关来源无法稳定复核："+f.path)
				out.RetryRequired = true
				continue
			}
			for _, e := range parsed.Events {
				if ids[e.RecordID] {
					events = append(events, e)
				}
			}
		}
	}
	for _, file := range cachedWorkBuddy {
		if !recheckWorkBuddy[file.row.App] {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		parsed, err := parseFile(file.path, file.row, opts.AcceptanceRoot, nil, nil)
		if err != nil || parsed.Stats.IOErrors != 0 || parsed.PendingTail || stamp(file.path, file.row, opts.AcceptanceRoot) != file.stamp {
			warn(file.row.App, sourceDisplayName(file.row.App)+" 的相关来源无法稳定复核："+file.path)
			out.RetryRequired = true
			continue
		}
		events = append(events, parsed.Events...)
	}
	if stats, ok := statsByAgent[model.MiMo]; ok {
		mround.project(now, out)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		stats.IOErrors += mround.ioErrors
		for _, s := range mround.staged {
			stats.AddFile(s.parsed.FileParse)
			hashCollectionFile(digest, s.file.Key.Path, *s.parsed.ContentSHA256, mimo.ParseRevision)
		}
		statsByAgent[model.MiMo] = stats
		events, registrations = mround.finish(known, opts.Refresh, events, registrations)
	}
	var ideConflict bool
	events, registrations, ideConflict, err = preflightAntigravityIDESessions(ctx, db, events, registrations, warn)
	if err != nil {
		return nil, err
	}
	if ideConflict {
		out.RetryRequired = true
	}
	batch := buildNativeBatchWithModels(events, func(e model.UsageEvent) (string, bool) {
		row, ok := agModels[e.SourcePath]
		step, err := strconv.ParseUint(e.RecordID, 10, 64)
		if !ok || err != nil {
			return "", false
		}
		return row.Model(step)
	})
	for _, app := range sourceOrder {
		if n := batch.Rejected[app]; n != 0 {
			warn(app, fmt.Sprintf("%d 条事件字段不合法，未写入历史库（其余照常入账）", n))
		}
	}
	if batch.retryRejected(registrations) {
		out.RetryRequired = true
	}
	written, err := db.WriteCollectedWithRegistrations(ctx, batch.Writes, append(retractions, batch.Retractions...), registrations, quotaPairs...)
	if err != nil {
		return nil, err
	}
	for _, path := range zround.files {
		key := strings.ToLower(filepath.Clean(path))
		legacy := written.ZCodeLegacySessions[key]
		if legacy != 0 {
			out.recordZCodeFault(SourceFault{Kind: FaultZCodeLegacySession, Path: path, Actual: legacy}, fmt.Sprintf("%d 条旧请求的会话无法还原，保留已采信的用量", legacy))
		}
		if written.ZCodeConflicts[key] > legacy {
			out.addZCodeFault(path, FaultZCodeConflict, nil)
		}
	}
	for _, rec := range registrations {
		if rec.Key.App == model.OpenCode && written.OpenCodeConflicts[rec.Key.Path] > 0 {
			out.RetryRequired = true
			out.addOpenCodeFault(rec.Key.Path, FaultOpenCodeConflict)
		}
	}
	if len(written.QoderConflicts) != 0 {
		for _, rec := range registrations {
			if written.QoderConflicts[history.SourceFileKey{App: rec.Key.App, Path: rec.Key.Path}] > 0 {
				out.RetryRequired = true
				out.addQoderFault(rec.Key.App, rec.Key.Path, FaultQoderConflict)
			}
		}
	}
	out.RetryRequired = out.RetryRequired || written.MiMoRetained > 0
	var conflicts uint64
	for _, n := range written.MiMoConflicts {
		conflicts += n
	}
	out.recordMiMoFault(FaultMiMoRetained, "", written.MiMoRetained, "保留上次已核对用量")
	out.recordMiMoFault(FaultMiMoRepeated, "", written.MiMoRepeated, "连续采集仍未决")
	out.recordMiMoFault(FaultMiMoConflicts, "", conflicts, "来源冲突，已保留原用量和项目")
	if written.AmbiguousModels != 0 {
		warn(model.Codex, fmt.Sprintf("Codex 模型归属纠正候选不唯一：跳过 %d 条", written.AmbiguousModels))
	}
	for _, app := range sourceOrder {
		if n := written.UnprovenNative[app]; n > 0 {
			warn(app, fmt.Sprintf("%s 有 %d 条旧请求缺少完整的胜出来源证据，已保留原用量和项目", sourceDisplayName(app), n))
			out.RetryRequired = true
		}
	}
	if written.UnprovenClaude != 0 {
		warn(model.ClaudeCode, fmt.Sprintf("Claude Code 有 %d 条旧请求缺少完整的胜出来源证据，已保留原用量和项目", written.UnprovenClaude))
		out.RetryRequired = true
	}
	if written.AmbiguousClaudeProxies != 0 {
		out.RetryRequired = true
	}
	if unresolvedQuota || written.AmbiguousQuotaPairs != 0 {
		warn(model.Codex, "Codex 额度通知后的部分计数缺少完整配对证据，保留原历史")
	}
	if len(missing) != 0 {
		if _, err := db.MarkSourcesMissing(ctx, missing); err != nil {
			return nil, err
		}
	}
	out.Generation, err = db.Generation(ctx)
	if err != nil {
		return nil, err
	}
	out.Changed = written.OpenCodeTotalsChanged || written.Inserted+written.Updated+written.Deleted > 0
	out.SourceFingerprint = hex.EncodeToString(digest.Sum(nil))
	for _, app := range sourceOrder {
		stats := statsByAgent[app]
		for _, drop := range batch.Dropped {
			if drop.Agent == app {
				if app == model.OpenCode {
					stats.DuplicatesDropped += drop.Count
				} else {
					stats.DuplicatesDropped = drop.Count
				}
				break
			}
		}
		stats.Events, err = db.EventCountOf(ctx, app)
		if err != nil {
			return nil, err
		}
		out.Sources = append(out.Sources, SourceReport{Agent: app, Stats: stats})
	}
	level := slog.LevelInfo
	if opts.Trigger == Auto && !out.Changed && written.AmbiguousModels == 0 {
		level = slog.LevelDebug
	}
	slog.Log(ctx, level, "历史库采集", "inserted", written.Inserted, "updated", written.Updated, "deleted", written.Deleted,
		"corrected_models", written.ModelsCorrected, "ambiguous_models", written.AmbiguousModels, "warnings", len(out.Warnings))
	return out, nil
}

func migrateLegacy(ctx context.Context, db *history.DB, path string, maxBytes int64) (string, error) {
	if maxBytes == 0 {
		maxBytes = 256 << 20
	}
	rep, err := cache.MigrateLegacy(ctx, db, filepath.Clean(path), cache.LegacyOptions{MaxBytes: maxBytes, ModelIdentity: modelid.IdentityKey})
	if err != nil || rep == nil || rep.Rejected == 0 {
		return "", err
	}
	return fmt.Sprintf("遗留缓存有 %d 条记录字段不合法，未迁入（其余已迁移）", rep.Rejected), nil
}
