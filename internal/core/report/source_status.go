package report

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
)

type SourceFaultKind string

const (
	FaultMiMoPending                      SourceFaultKind = "mimo_pending"
	FaultMiMoMalformed                    SourceFaultKind = "mimo_malformed"
	FaultMiMoUsageMissing                 SourceFaultKind = "mimo_usage_missing"
	FaultMiMoUsageNegative                SourceFaultKind = "mimo_usage_negative"
	FaultMiMoUsageInvalid                 SourceFaultKind = "mimo_usage_invalid"
	FaultMiMoUsageOverflow                SourceFaultKind = "mimo_usage_overflow"
	FaultMiMoUsageTotal                   SourceFaultKind = "mimo_usage_total"
	FaultMiMoForks                        SourceFaultKind = "mimo_forks"
	FaultMiMoUnverified                   SourceFaultKind = "mimo_unverified"
	FaultMiMoMax                          SourceFaultKind = "mimo_max"
	FaultMiMoDirs                         SourceFaultKind = "mimo_dirs"
	FaultMiMoModels                       SourceFaultKind = "mimo_models"
	FaultMiMoRetained                     SourceFaultKind = "mimo_retained"
	FaultMiMoRepeated                     SourceFaultKind = "mimo_repeated"
	FaultMiMoConflicts                    SourceFaultKind = "mimo_conflicts"
	FaultMiMoLimit                        SourceFaultKind = "mimo_limit"
	FaultMiMoInvalid                      SourceFaultKind = "mimo_invalid"
	FaultMiMoEnvIgnored                   SourceFaultKind = "mimo_envignored"
	FaultDeepSeekHarnessSQLiteUnsupported SourceFaultKind = "deepseek_harness_sqlite_unsupported"
	FaultDeepSeekHarnessEnvIgnored        SourceFaultKind = "deepseek_harness_env_ignored"
	FaultLegacyIDEUnavailable             SourceFaultKind = "legacy_ide_unavailable"
	FaultMissing                          SourceFaultKind = "missing"
	FaultUnreadable                       SourceFaultKind = "unreadable"
	FaultNotDirectory                     SourceFaultKind = "not_directory"
	FaultNotFile                          SourceFaultKind = "not_file"
	FaultCodeBuddyEnvIgnored              SourceFaultKind = "codebuddy_env_ignored"
	FaultZCodeBusy                        SourceFaultKind = "zcode_busy"
	FaultZCodeNoLedger                    SourceFaultKind = "zcode_no_ledger"
	FaultZCodeLimit                       SourceFaultKind = "zcode_limit"
	FaultZCodeInvalid                     SourceFaultKind = "zcode_invalid"
	FaultZCodeConflict                    SourceFaultKind = "zcode_conflict"
	FaultZCodeLegacySession               SourceFaultKind = "zcode_legacy_session"
	FaultZCodePartial                     SourceFaultKind = "zcode_partial"
	FaultZCodeEnvIgnored                  SourceFaultKind = "zcode_env_ignored"
	FaultZCodeEnvPreference               SourceFaultKind = "zcode_env_preference"
	FaultQoderKeyMissing                  SourceFaultKind = "qoder_key_missing"
	FaultQoderDecryption                  SourceFaultKind = "qoder_decryption"
	FaultQoderMalformed                   SourceFaultKind = "qoder_malformed"
	FaultQoderProjectRoot                 SourceFaultKind = "qoder_project_root"
	FaultQoderAmbiguous                   SourceFaultKind = "qoder_ambiguous"
	FaultQoderConflict                    SourceFaultKind = "qoder_conflict"
	FaultOpenCodeEnvIgnored               SourceFaultKind = "opencode_env_ignored"
	FaultOpenCodeLimit                    SourceFaultKind = "opencode_limit"
	FaultOpenCodeRead                     SourceFaultKind = "opencode_read"
	FaultOpenCodePartial                  SourceFaultKind = "opencode_partial"
	FaultOpenCodeCoverage                 SourceFaultKind = "opencode_coverage"
	FaultOpenCodeConflict                 SourceFaultKind = "opencode_conflict"
	FaultRootConflict                     SourceFaultKind = "root_conflict"
	FaultFileConflict                     SourceFaultKind = "file_conflict"
)

func (k SourceFaultKind) IsMiMoRuntime() bool {
	return strings.HasPrefix(string(k), "mimo_") && k != FaultMiMoEnvIgnored
}

func (k SourceFaultKind) IsOpenCodeRuntime() bool {
	return k != FaultOpenCodeEnvIgnored && strings.HasPrefix(string(k), "opencode_")
}

func (s *CollectionSnapshot) addOpenCodeFault(path string, kind SourceFaultKind) {
	reason := "无法读取用量库，已保留历史统计"
	switch kind {
	case FaultOpenCodeLimit:
		reason = "用量暂存超出上限，已保留历史统计"
	case FaultOpenCodePartial:
		reason = "已跳过无效用量记录"
	case FaultOpenCodeCoverage:
		reason = "部分用量无法核实到请求，仅统计可核实的明细"
	case FaultOpenCodeConflict:
		reason = "副本冲突，保留已采信数据"
	}
	msg := "OpenCode · " + reason + " (" + path + ")"
	s.openCodeFaults = append(s.openCodeFaults, SourceFault{Path: path, Kind: kind, WarningText: msg})
	s.Warnings = append(s.Warnings, CollectionWarning{Agent: model.OpenCode, Message: msg})
}

func (k SourceFaultKind) IsQoderRuntime() bool {
	return strings.HasPrefix(string(k), "qoder_")
}

// SourceFault contains structured display parameters, not OS error prose.
// A file conflict identifies each affected configured root, not its linked
// file. The collection warning retains the individual file's path.
type SourceFault struct {
	// WarningText identifies the same diagnostic in the plain-text API warnings.
	WarningText string          `json:"-"`
	Kind        SourceFaultKind `json:"kind"`
	Path        string          `json:"path"`
	Peer        string          `json:"peer,omitempty"`
	Actual      uint64          `json:"actual,omitempty"`
	Limit       uint64          `json:"limit,omitempty"`
	Unit        string          `json:"unit,omitempty"`
}

type SourceStatus struct {
	MiMoRuntimeRevision     uint64          `json:"-"`
	ZCodeRuntimeRevision    uint64          `json:"-"`
	QoderRuntimeRevision    uint64          `json:"-"`
	OpenCodeRuntimeRevision uint64          `json:"-"`
	Agent                   model.AgentKind `json:"agent"`
	Dir                     string          `json:"dir"`
	Enabled                 bool            `json:"enabled"`
	Exists                  bool            `json:"exists"`
	Files                   uint64          `json:"files"`
	State                   string          `json:"state"`
	Diagnostics             []SourceFault   `json:"diagnostics,omitempty"`
}

// RepresentativeFirstDiagnostics returns the display order for a notice.
// The diagnostic responsible for the chosen state and directory heads the
// list, while every other item keeps its reported order.
func (s SourceStatus) RepresentativeFirstDiagnostics() []SourceFault {
	faults := slices.Clone(s.Diagnostics)
	for i, f := range faults {
		if f.Path != s.Dir {
			continue
		}
		match := (s.State == "conflict" && (f.Kind == FaultRootConflict || f.Kind == FaultFileConflict)) ||
			(s.State == "inaccessible" && (f.Kind == FaultUnreadable || f.Kind == FaultNotDirectory || f.Kind == FaultNotFile)) ||
			(s.State == "missing" && f.Kind == FaultMissing)
		if match {
			copy(faults[1:i+1], faults[:i])
			faults[0] = f
			break
		}
	}
	return faults
}

// SourceRootObservation reports one source after shared file arbitration.
// RootIndex is the row position in ResolvedSources.Roots, including rows
// that were not selected and therefore have no observation.
type SourceRootObservation struct {
	RootIndex    int
	Files        uint64
	FileConflict bool
	DSHSQLite    bool
}

var statusAgentOrder = model.AgentKinds()

// BuildSourceStatuses combines resolved metadata and the already arbitrated
// file claims. Both collection and the settings/overview status query can
// use this classification without reopening any source file.
func BuildSourceStatuses(configured settings.Settings, resolved discovery.ResolvedSources, observations []SourceRootObservation) []SourceStatus {
	return sourceStatusesFor(configured, resolved, observations, nil)
}

func sourceStatusesFor(configured settings.Settings, resolved discovery.ResolvedSources, observations []SourceRootObservation, filter *model.AgentKind) []SourceStatus {
	byRoot := indexSourceObservations(observations)
	out := make([]SourceStatus, 0, len(statusAgentOrder))
	for _, app := range statusAgentOrder {
		if includeAgent(filter, app) {
			out = append(out, buildSourceStatus(app, configured.SourceConfig(app), resolved, byRoot))
		}
	}
	return out
}

func indexSourceObservations(observations []SourceRootObservation) map[int]SourceRootObservation {
	byRoot := make(map[int]SourceRootObservation, len(observations))
	for _, o := range observations {
		byRoot[o.RootIndex] = o
	}
	return byRoot
}

func buildSourceStatus(app model.AgentKind, config settings.SourceConfig, resolved discovery.ResolvedSources, observations map[int]SourceRootObservation) SourceStatus {
	out := SourceStatus{Agent: app, Enabled: config.Enabled}
	rows := resolved.Roots
	var first, firstActive, ready, withFiles *discovery.ResolvedRoot
	var fileConflict, rootConflict, inaccessible, explicitMissing *discovery.ResolvedRoot
	var active []*discovery.ResolvedRoot
	legacyExplicit := (app == model.ClaudeCode || app == model.Codex) && config.LegacyFormat &&
		config.Dir != nil && strings.TrimSpace(*config.Dir) != ""
	codexEnvReady := false

	for i := range rows {
		row := &rows[i]
		if row.App != app {
			continue
		}
		if first == nil {
			first = row
		}
		if !row.EffectiveEnabled {
			continue
		}
		if firstActive == nil {
			firstActive = row
		}
		active = append(active, row)
		if row.ConflictWith == "" && row.State == discovery.Ready {
			if ready == nil {
				ready = row
			}
			if app == model.Codex && slices.ContainsFunc(row.Origins, isEnabledCodexEnv) {
				codexEnvReady = true
			}
		}
		if row.ConflictWith != "" && (rootConflict == nil || (rootConflict.State != discovery.Ready && row.State == discovery.Ready)) {
			rootConflict = row
		}
		if inaccessible == nil && (row.State == discovery.NoPermission || row.State == discovery.NotADirectory || row.State == discovery.NotAFile) {
			inaccessible = row
		}
		if row.SelectedForCollection() {
			got := observations[i]
			out.Files += got.Files
			if app == model.DeepSeekHarness && got.DSHSQLite {
				out.Diagnostics = append(out.Diagnostics, SourceFault{Kind: FaultDeepSeekHarnessSQLiteUnsupported, Path: row.DisplayPath})
			}
			if got.Files > 0 && withFiles == nil {
				withFiles = row
			}
			if got.FileConflict {
				if fileConflict == nil {
					fileConflict = row
				}
				out.Diagnostics = append(out.Diagnostics, SourceFault{Kind: FaultFileConflict, Path: row.DisplayPath})
			}
		}
	}

	for _, row := range active {
		if fault, ok := activeRootConflict(*row); ok {
			out.Diagnostics = append(out.Diagnostics, fault)
		}
		switch row.State {
		case discovery.NoPermission:
			out.Diagnostics = append(out.Diagnostics, SourceFault{Kind: FaultUnreadable, Path: row.DisplayPath})
		case discovery.NotADirectory:
			out.Diagnostics = append(out.Diagnostics, SourceFault{Kind: FaultNotDirectory, Path: row.DisplayPath})
		case discovery.NotAFile:
			out.Diagnostics = append(out.Diagnostics, SourceFault{Kind: FaultNotFile, Path: row.DisplayPath})
		}
	}
	for _, row := range active {
		if row.State != discovery.Missing {
			continue
		}
		explicit := legacyExplicit || slices.ContainsFunc(row.Origins, func(origin discovery.RootOrigin) bool {
			return origin.Enabled && origin.Kind != discovery.DefaultOrigin && !(codexEnvReady && isEnabledCodexEnv(origin))
		})
		if explicit {
			if explicitMissing == nil {
				explicitMissing = row
			}
			out.Diagnostics = append(out.Diagnostics, SourceFault{Kind: FaultMissing, Path: row.DisplayPath})
		}
	}

	out.Exists = out.Files > 0 || fileConflict != nil || ready != nil || (rootConflict != nil && rootConflict.State == discovery.Ready)
	var representative *discovery.ResolvedRoot
	switch {
	case !out.Enabled || firstActive == nil:
		out.State = "disabled"
	case withFiles != nil:
		out.State, representative = "ready", withFiles
	case fileConflict != nil:
		out.State, representative = "conflict", fileConflict
	case rootConflict != nil:
		out.State, representative = "conflict", rootConflict
	case inaccessible != nil:
		out.State, representative = "inaccessible", inaccessible
	case explicitMissing != nil:
		out.State, representative = "missing", explicitMissing
	case ready != nil:
		out.State, representative = "empty", ready
	default:
		out.State = "not_installed"
	}
	if representative == nil {
		representative = firstActive
	}
	if representative == nil {
		representative = first
	}
	if representative != nil {
		out.Dir = representative.DisplayPath
	}
	if out.Enabled {
		switch app {
		case model.OpenCode:
			for _, env := range resolved.OpenCodeIgnoredEnv {
				out.Diagnostics = append(out.Diagnostics, SourceFault{Kind: FaultOpenCodeEnvIgnored, Path: env})
			}
		case model.MiMo:
			for _, env := range resolved.MiMoIgnoredEnv {
				out.Diagnostics = append(out.Diagnostics, SourceFault{Kind: FaultMiMoEnvIgnored, Path: env})
			}
		case model.DeepSeekHarness:
			if name := resolved.DeepSeekHarnessIgnoredEnv; name != "" {
				out.Diagnostics = append(out.Diagnostics, SourceFault{Kind: FaultDeepSeekHarnessEnvIgnored, Path: name})
			}
		case model.CodeBuddyCLI:
			if name := resolved.CodeBuddyIgnoredEnv; name != "" {
				out.Diagnostics = append(out.Diagnostics, SourceFault{Kind: FaultCodeBuddyEnvIgnored, Path: name})
			}
		case model.ZCode:
			if name := resolved.ZCodeIgnoredEnv; name != "" {
				out.Diagnostics = append(out.Diagnostics, SourceFault{Kind: FaultZCodeEnvIgnored, Path: name})
			}
			if resolved.ZCodeEnvPreference {
				out.Diagnostics = append(out.Diagnostics, SourceFault{Kind: FaultZCodeEnvPreference, Path: "ZCODE_SESSION_DB_PATH"})
			}
		}
	}
	return out
}

func discoveryCoversRoot(root discovery.ResolvedRoot, rows []SourceStatus) bool {
	if root.State == discovery.Ready {
		return false
	}
	for _, row := range rows {
		if row.Agent != root.App {
			continue
		}
		for _, f := range row.Diagnostics {
			if f.Path == root.DisplayPath {
				switch f.Kind {
				case FaultMissing, FaultNotDirectory, FaultNotFile, FaultUnreadable:
					return true
				}
			}
		}
	}
	return false
}

// A discovery warning can describe several apps. Keep that relationship
// separate from its translated text and the frozen summary JSON.
type warningOwners [len(statusAgentOrder)]bool

func (o *warningOwners) add(app model.AgentKind) {
	if i := slices.Index(statusAgentOrder[:], app); i >= 0 {
		o[i] = true
	}
}

func (o warningOwners) has(app model.AgentKind) bool {
	i := slices.Index(statusAgentOrder[:], app)
	return i >= 0 && o[i]
}

// WarningCoveredBySource keeps the query's original diagnostics available
// to callers. A view with live source rows uses those for root faults, even
// after a diagnostic-only recovery left its paged query unchanged.
func (s SummaryReport) WarningCoveredBySource(index int, rows []SourceStatus) bool {
	if index < 0 || index >= len(s.warningSources) {
		return false
	}
	owners := s.warningSources[index]
	return owners != (warningOwners{}) && slices.ContainsFunc(rows, func(row SourceStatus) bool { return owners.has(row.Agent) })
}

// sameDiscovery compares two rows built before runtime diagnostics are added.
func (s SourceStatus) sameDiscovery(other SourceStatus) bool {
	return s.Agent == other.Agent && s.Dir == other.Dir && s.Enabled == other.Enabled && s.Exists == other.Exists &&
		s.Files == other.Files && s.State == other.State && slices.Equal(s.Diagnostics, other.Diagnostics)
}

func isEnabledCodexEnv(o discovery.RootOrigin) bool {
	return o.Enabled && o.Kind == discovery.EnvOrigin && o.EnvVar == "CODEX_HOME"
}

// SourceFileClaim carries only candidate identity and path metadata. The
// caller resolves Identity at the appropriate collection security boundary.
type SourceFileClaim struct {
	RootIndex int
	Path      string
	Identity  string
}

type SourceFileAttribution struct {
	FilesByRoot   [][]string
	Observations  []SourceRootObservation
	Warnings      []string
	warningOwners []warningOwners // same order as Warnings
}

// ArbitrateSourceClaims isolates all owners of a path claimed by multiple
// applications. Same-app duplicates belong to the smallest canonical root
// key, then the original root position.
func ArbitrateSourceClaims(resolved discovery.ResolvedSources, claims []SourceFileClaim) SourceFileAttribution {
	rows := resolved.Roots
	out := SourceFileAttribution{FilesByRoot: make([][]string, len(rows))}
	conflicts := make([]bool, len(rows))
	rootKeys := make([]string, len(rows))
	for i := range rows {
		rootKeys[i] = strings.ToLower(rows[i].DiscoveryPath())
	}
	groups := make(map[string][]SourceFileClaim)
	for _, c := range claims {
		if c.RootIndex < 0 || c.RootIndex >= len(rows) || !rows[c.RootIndex].SelectedForCollection() ||
			c.Path == "" || c.Identity == "" {
			continue
		}
		groups[c.Identity] = append(groups[c.Identity], c)
	}
	for _, identity := range slices.Sorted(maps.Keys(groups)) {
		group := groups[identity]
		first, winner := group[0], group[0]
		apps := make(map[string]struct{})
		for _, c := range group {
			apps[rows[c.RootIndex].App.String()] = struct{}{}
			if c.RootIndex < first.RootIndex || (c.RootIndex == first.RootIndex && c.Path < first.Path) {
				first = c
			}
			a, b := rootKeys[c.RootIndex], rootKeys[winner.RootIndex]
			if a < b || (a == b && (c.RootIndex < winner.RootIndex || c.RootIndex == winner.RootIndex && c.Path < winner.Path)) {
				winner = c
			}
		}
		if len(apps) > 1 {
			var owners warningOwners
			for _, c := range group {
				conflicts[c.RootIndex] = true
				owners.add(rows[c.RootIndex].App)
			}
			out.warningOwners = append(out.warningOwners, owners)
			out.Warnings = append(out.Warnings, fmt.Sprintf(
				"文件归属冲突：%s 同时被 %s 认领；本轮隔离该文件（其余来源照常读取）",
				first.Path, strings.Join(slices.Sorted(maps.Keys(apps)), " 与 "),
			))
			continue
		}
		out.FilesByRoot[winner.RootIndex] = append(out.FilesByRoot[winner.RootIndex], winner.Path)
	}
	for i := range rows {
		if rows[i].SelectedForCollection() {
			slices.Sort(out.FilesByRoot[i])
			out.Observations = append(out.Observations, SourceRootObservation{
				RootIndex: i, Files: uint64(len(out.FilesByRoot[i])), FileConflict: conflicts[i],
			})
		}
	}
	return out
}

// activeRootConflict is the resolved fault common to both the structured
// source status and the collection warning. Neither has to probe an excluded
// root to present it.
func activeRootConflict(row discovery.ResolvedRoot) (SourceFault, bool) {
	if !row.EffectiveEnabled || row.ConflictWith == "" {
		return SourceFault{}, false
	}
	return SourceFault{Kind: FaultRootConflict, Path: row.DisplayPath, Peer: row.ConflictWith}, true
}

func rootConflictWarnings(roots []discovery.ResolvedRoot) []CollectionWarning {
	// With three or more conflicting roots, a peer may report a different
	// first conflict. Index both endpoints before deduplicating path pairs.
	apps := make(map[string][]model.AgentKind)
	for _, row := range roots {
		if _, active := activeRootConflict(row); active {
			apps[row.DisplayPath] = append(apps[row.DisplayPath], row.App)
		}
	}
	seen := make(map[[2]string]bool)
	var warnings []CollectionWarning
	for _, row := range roots {
		fault, ok := activeRootConflict(row)
		if !ok {
			continue
		}
		key := [2]string{fault.Path, fault.Peer}
		if key[0] > key[1] {
			key[0], key[1] = key[1], key[0]
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		var owners warningOwners
		for _, path := range key {
			for _, app := range apps[path] {
				owners.add(app)
			}
		}
		warnings = append(warnings, CollectionWarning{shared: owners, Message: fmt.Sprintf(
			"跨应用来源根重叠：%s 与 %s 相同或互为父子，本轮双方都不读取", key[0], key[1],
		)})
	}
	return warnings
}
