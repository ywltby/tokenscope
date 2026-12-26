package report

import (
	"context"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/model"
)

type checkedDiscovery struct {
	SourceStatus
	round uint64
}

// One directory can be read through several application filters. Keep
// discovery per application and runtime faults on their own revision so a
// settings change never reorders diagnostics in a frozen usage query.
type sourceDiagnostics struct {
	mimoRuntimeRevision     uint64
	mimoFaults              []SourceFault
	round                   uint64
	collected               map[model.AgentKind]checkedDiscovery
	observed                map[model.AgentKind]SourceStatus
	noticeRevision          uint64
	zcodeRuntimeRevision    uint64
	zcodeFaults             []SourceFault
	qoderRuntimeRevision    uint64
	qoderFaults             []SourceFault
	qoderCNRuntimeRevision  uint64
	qoderCNFaults           []SourceFault
	openCodeRuntimeRevision uint64
	openCodeFaults          []SourceFault
}

func (s *Service) updateSourceDiagnostics(dataDir string, current *CollectionSnapshot) *collectionstatus.SourceDiagnosticsChange {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.sourceStates[dataDir]
	if state == nil {
		state = &sourceDiagnostics{collected: make(map[model.AgentKind]checkedDiscovery), observed: make(map[model.AgentKind]SourceStatus)}
		s.sourceStates[dataDir] = state
	}
	state.round++
	changed := false
	for _, row := range current.discoveryRows {
		prior, known := state.collected[row.Agent]
		observed, wasRead := state.observed[row.Agent]
		if !known || !prior.sameDiscovery(row) || wasRead && !observed.sameDiscovery(row) {
			changed = true
		}
		state.collected[row.Agent] = checkedDiscovery{row, state.round}
		delete(state.observed, row.Agent)
		if row.Agent == model.MiMo {
			if !known || !slices.Equal(state.mimoFaults, current.mimoFaults) {
				changed = true
				state.mimoRuntimeRevision++
				state.mimoFaults = slices.Clone(current.mimoFaults)
			}
			current.mimoRuntimeRevision = state.mimoRuntimeRevision
		}
		if row.Agent == model.ZCode {
			if !known || !slices.Equal(state.zcodeFaults, current.zcodeFaults) {
				changed = true
				state.zcodeRuntimeRevision++
				state.zcodeFaults = slices.Clone(current.zcodeFaults)
			}
			current.zcodeRuntimeRevision = state.zcodeRuntimeRevision
		}
		if row.Agent == model.Qoder {
			if !known || !slices.Equal(state.qoderFaults, current.qoderFaults) {
				changed = true
				state.qoderRuntimeRevision++
				state.qoderFaults = slices.Clone(current.qoderFaults)
			}
			current.qoderRuntimeRevision = state.qoderRuntimeRevision
		}
		if row.Agent == model.QoderCN {
			if !known || !slices.Equal(state.qoderCNFaults, current.qoderCNFaults) {
				changed = true
				state.qoderCNRuntimeRevision++
				state.qoderCNFaults = slices.Clone(current.qoderCNFaults)
			}
			current.qoderCNRuntimeRevision = state.qoderCNRuntimeRevision
		}
		if row.Agent == model.OpenCode {
			if !known || !slices.Equal(state.openCodeFaults, current.openCodeFaults) {
				changed = true
				state.openCodeRuntimeRevision++
				state.openCodeFaults = slices.Clone(current.openCodeFaults)
			}
			current.openCodeRuntimeRevision = state.openCodeRuntimeRevision
		}
	}
	current.discoveryRows = nil
	if !changed {
		return nil
	}
	state.noticeRevision++
	return &collectionstatus.SourceDiagnosticsChange{DataDir: dataDir, Revision: state.noticeRevision}
}

// An independent walk can have seen a temporary fault even when two
// consecutive collections agree. Never let an older walk restore a fault
// after its replacement notification has been sent.
func (s *Service) observeDiscovery(ctx context.Context, dataDir string, revision, round uint64, rows []SourceStatus, canRetry bool) (retry bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.sourceStates[dataDir]
	if ctx.Err() != nil || state == nil || state.noticeRevision != revision {
		return false
	}
	// A stable collection sends no notice. If it verified this very
	// source during a conflicting walk, resolve the order once outside
	// the lock. Other applications cannot invalidate this observation.
	if canRetry {
		for _, row := range rows {
			if prior := state.collected[row.Agent]; prior.round > round && !prior.sameDiscovery(row) {
				return true
			}
		}
	}
	for _, row := range rows {
		previous, ok := state.collected[row.Agent]
		if !ok || previous.sameDiscovery(row) {
			delete(state.observed, row.Agent)
			continue
		}
		row.Diagnostics = slices.Clone(row.Diagnostics)
		state.observed[row.Agent] = row
	}
	return false
}

// SourceStatuses adds the last collection's runtime diagnoses for the
// currently selected files without opening a usage database from settings.
func (s *Service) SourceStatuses(ctx context.Context, opts SummaryOptions) ([]SourceStatus, error) {
	opts, err := opts.withSourceScope()
	if err != nil {
		return nil, err
	}
	return s.readSourceStatuses(ctx, opts, true)
}

func (s *Service) readSourceStatuses(ctx context.Context, opts SummaryOptions, canRetry bool) ([]SourceStatus, error) {
	// Pair this discovery walk with the runtime state at its start. A
	// newer collection may know about a source this walk did not see.
	var revision, noticeRevision, round uint64
	var faults, miMoFaults, qoderFaults, qoderCNFaults, openCodeFaults []SourceFault
	var miMoRevision, qoderRevision, qoderCNRevision, openCodeRevision uint64
	s.mu.Lock()
	if state := s.sourceStates[opts.DataDir]; state != nil {
		miMoRevision, miMoFaults = state.mimoRuntimeRevision, slices.Clone(state.mimoFaults)
		revision, faults = state.zcodeRuntimeRevision, slices.Clone(state.zcodeFaults)
		qoderRevision, qoderFaults = state.qoderRuntimeRevision, slices.Clone(state.qoderFaults)
		qoderCNRevision, qoderCNFaults = state.qoderCNRuntimeRevision, slices.Clone(state.qoderCNFaults)
		openCodeRevision, openCodeFaults = state.openCodeRuntimeRevision, slices.Clone(state.openCodeFaults)
		noticeRevision, round = state.noticeRevision, state.round
	}
	s.mu.Unlock()
	stage, err := listSourceClaims(ctx, resolvedSources(opts), opts.AcceptanceRoot)
	if err != nil {
		return nil, err
	}
	rows := BuildSourceStatuses(opts.Settings, stage.Resolved, stage.Attribution.Observations)
	if s.observeDiscovery(ctx, opts.DataDir, noticeRevision, round, rows, canRetry) {
		return s.readSourceStatuses(ctx, opts, false)
	}
	for i := range rows {
		var current []SourceFault
		switch rows[i].Agent {
		case model.AntigravityIDE:
			if rows[i].Enabled && rows[i].Files > 0 {
				if _, err := prepareIDEReader(ctx, opts); err != nil {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					current = []SourceFault{{Kind: FaultLegacyIDEUnavailable, WarningText: LegacyIDEUnavailable}}
				}
			}
		case model.ZCode:
			rows[i].ZCodeRuntimeRevision = revision
			current = faults
		case model.MiMo:
			rows[i].MiMoRuntimeRevision = miMoRevision
			current = miMoFaults
		case model.Qoder:
			rows[i].QoderRuntimeRevision = qoderRevision
			current = qoderFaults
		case model.QoderCN:
			rows[i].QoderRuntimeRevision = qoderCNRevision
			current = qoderCNFaults
		case model.OpenCode:
			rows[i].OpenCodeRuntimeRevision = openCodeRevision
			current = openCodeFaults
		default:
			continue
		}
		if !rows[i].Enabled {
			continue
		}
		for _, fault := range current {
			for _, root := range stage.Resolved.Roots {
				if root.App == rows[i].Agent && root.SelectedForCollection() && faultMatchesRoot(fault.Path, root.DiscoveryPath()) {
					rows[i].Diagnostics = append(rows[i].Diagnostics, fault)
					break
				}
			}
		}
	}
	return rows, nil
}

func faultMatchesRoot(faultPath, rootPath string) bool {
	if faultPath == "" {
		return true
	}
	cleanFault := filepath.Clean(faultPath)
	cleanRoot := filepath.Clean(rootPath)
	if strings.EqualFold(cleanFault, cleanRoot) {
		return true
	}
	rel, err := filepath.Rel(cleanRoot, cleanFault)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && filepath.IsLocal(rel)
}
