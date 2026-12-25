package history

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelid"
)

// AntigravityIDECandidate is a complete, not-yet-written legacy IDE session.
// Events carry the already validated projection; Groups is its durable
// evidence. The history transaction commits both or neither.
type AntigravityIDECandidate struct {
	File   SourceFileKey
	Groups []model.AntigravityIDEGroup
	Events []model.UsageEvent
}

type ideGroupKey struct {
	cascade, trajectory, kind string
	index                     int64
}

type ideGroupEvidence struct {
	detailed bool
	ids      []string
}

type ideFact struct {
	tsSeconds, tsNanos    int64
	modelRaw              string
	modelIdentity         string
	modelMissing          bool
	input, output         uint64
	cacheWrite, cacheRead uint64
}

// normalizeAntigravityIDEGroups compacts response IDs and rejects malformed
// or conflicting duplicates before any evidence reaches SQLite.
func normalizeAntigravityIDEGroups(groups []model.AntigravityIDEGroup) (map[ideGroupKey]ideGroupEvidence, bool) {
	out := make(map[ideGroupKey]ideGroupEvidence, len(groups))
	for _, group := range groups {
		if group.CascadeID == "" || group.TrajectoryID == "" || group.Kind == "" || group.Index < 0 {
			return nil, false
		}
		ids := slices.Clone(group.ResponseIDs)
		sort.Strings(ids)
		ids = slices.Compact(ids)
		if len(ids) == 0 {
			return nil, false
		}
		for _, id := range ids {
			if id == "" {
				return nil, false
			}
		}
		if !group.Detailed && len(ids) != 1 {
			return nil, false
		}
		key := ideGroupKey{group.CascadeID, group.TrajectoryID, group.Kind, int64(group.Index)}
		evidence := ideGroupEvidence{detailed: group.Detailed, ids: ids}
		if previous, ok := out[key]; ok {
			if previous.detailed != evidence.detailed || !slices.Equal(previous.ids, evidence.ids) {
				return nil, false
			}
			continue
		}
		out[key] = evidence
	}
	return out, true
}

func ideGroupEvidenceEqual(a, b ideGroupEvidence) bool {
	return a.detailed == b.detailed && slices.Equal(a.ids, b.ids)
}

func ideGroupCompatible(stored, current ideGroupEvidence) bool {
	if stored.detailed != current.detailed {
		return false
	}
	if !stored.detailed {
		return len(stored.ids) == 1 && len(current.ids) == 1 && stored.ids[0] == current.ids[0]
	}
	// Detailed groups may gain new retry responses. Losing a previously
	// accepted response would make the layer unprovably smaller.
	for _, id := range stored.ids {
		if _, ok := slices.BinarySearch(current.ids, id); !ok {
			return false
		}
	}
	return true
}

func ideGroupLevel(evidence ideGroupEvidence) string {
	if evidence.detailed {
		return "detail"
	}
	return "summary"
}

func sortedIDEGroupKeys(groups map[ideGroupKey]ideGroupEvidence) []ideGroupKey {
	keys := make([]ideGroupKey, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].cascade != keys[j].cascade {
			return keys[i].cascade < keys[j].cascade
		}
		if keys[i].trajectory != keys[j].trajectory {
			return keys[i].trajectory < keys[j].trajectory
		}
		if keys[i].kind != keys[j].kind {
			return keys[i].kind < keys[j].kind
		}
		return keys[i].index < keys[j].index
	})
	return keys
}

func loadAntigravityIDEStoredGroups(ctx context.Context, q *sqlcgen.Queries, cascades []string) (map[string]map[ideGroupKey]ideGroupEvidence, error) {
	result := make(map[string]map[ideGroupKey]ideGroupEvidence)
	seen := make(map[string]bool)
	sort.Strings(cascades)
	for _, cascade := range cascades {
		if cascade == "" || seen[cascade] {
			continue
		}
		seen[cascade] = true
		rows, err := q.ListAntigravityIDEGroupsByCascade(ctx, cascade)
		if err != nil {
			return nil, err
		}
		groups := make(map[ideGroupKey]ideGroupEvidence, len(rows))
		for _, row := range rows {
			var detailed bool
			switch row.Level {
			case "summary":
				detailed = false
			case "detail":
				detailed = true
			default:
				return nil, fmt.Errorf(model.AntigravityIDEName+" 组层级无效：%q", row.Level)
			}
			groups[ideGroupKey{row.CascadeID, row.TrajectoryID, row.Kind, row.GroupIndex}] = ideGroupEvidence{detailed: detailed}
		}
		responses, err := q.ListAntigravityIDEGroupResponsesByCascade(ctx, cascade)
		if err != nil {
			return nil, err
		}
		for _, row := range responses {
			key := ideGroupKey{row.CascadeID, row.TrajectoryID, row.Kind, row.GroupIndex}
			group, ok := groups[key]
			if !ok {
				return nil, errors.New(model.AntigravityIDEName + " 组响应证据缺少组层级")
			}
			group.ids = append(group.ids, row.ResponseID)
			groups[key] = group
		}
		for key, group := range groups {
			sort.Strings(group.ids)
			group.ids = slices.Compact(group.ids)
			groups[key] = group
		}
		result[cascade] = groups
	}
	return result, nil
}

// antigravityIDEGroupConflicts checks both cross-candidate consistency and
// durable evidence. Files with any incompatible or ambiguous group are
// reported whole; callers must not publish partial sessions.
func antigravityIDEGroupConflicts(ctx context.Context, q *sqlcgen.Queries, files []SourceFileRecord) (map[SourceFileKey]bool, error) {
	type fileInfo struct {
		key    SourceFileKey
		groups map[ideGroupKey]ideGroupEvidence
	}
	infos := make([]fileInfo, 0, len(files))
	byKey := make(map[ideGroupKey][]int)
	cascades := make([]string, 0, len(files))
	conflicts := make(map[SourceFileKey]bool)
	for _, file := range files {
		if len(file.AntigravityIDEGroups) == 0 {
			continue
		}
		groups, ok := normalizeAntigravityIDEGroups(file.AntigravityIDEGroups)
		if !ok {
			conflicts[file.Key] = true
			continue
		}
		info := fileInfo{key: file.Key, groups: groups}
		index := len(infos)
		infos = append(infos, info)
		for key := range groups {
			byKey[key] = append(byKey[key], index)
			cascades = append(cascades, key.cascade)
		}
	}
	// When two files in this round disagree, neither is authoritative. Do not
	// let path enumeration order pick a winner before durable history exists.
	for key, indices := range byKey {
		if len(indices) < 2 {
			continue
		}
		first := infos[indices[0]].groups[key]
		disagree := false
		for _, index := range indices[1:] {
			if !ideGroupEvidenceEqual(first, infos[index].groups[key]) {
				disagree = true
				break
			}
		}
		if !disagree {
			continue
		}
		for _, index := range indices {
			conflicts[infos[index].key] = true
		}
	}
	stored, err := loadAntigravityIDEStoredGroups(ctx, q, cascades)
	if err != nil {
		return nil, err
	}
	for _, info := range infos {
		if conflicts[info.key] {
			continue
		}
		for key, evidence := range info.groups {
			previous, ok := stored[key.cascade][key]
			if !ok {
				continue
			}
			if !ideGroupCompatible(previous, evidence) {
				conflicts[info.key] = true
				break
			}
		}
	}
	return conflicts, nil
}

// writeAntigravityIDEGroups atomically records the group evidence for files
// whose successful fingerprint is being committed. It is called inside the
// event transaction.
func writeAntigravityIDEGroups(ctx context.Context, q *sqlcgen.Queries, files []SourceFileRecord) (bool, error) {
	selected := make([]SourceFileRecord, 0, len(files))
	for _, file := range files {
		if len(file.AntigravityIDEGroups) != 0 && file.Fingerprint != "" {
			selected = append(selected, file)
		}
	}
	if len(selected) == 0 {
		return false, nil
	}
	conflicts, err := antigravityIDEGroupConflicts(ctx, q, selected)
	if err != nil {
		return false, err
	}
	if len(conflicts) != 0 {
		return false, errors.New(model.AntigravityIDEName + " 分组证据冲突，拒绝整批写入")
	}
	changed := false
	for _, file := range selected {
		groups, ok := normalizeAntigravityIDEGroups(file.AntigravityIDEGroups)
		if !ok {
			return false, errors.New(model.AntigravityIDEName + " 分组证据无效")
		}
		for _, key := range sortedIDEGroupKeys(groups) {
			evidence := groups[key]
			inserted, err := q.AddAntigravityIDEGroup(ctx, sqlcgen.AddAntigravityIDEGroupParams{
				CascadeID: key.cascade, TrajectoryID: key.trajectory, Kind: key.kind, GroupIndex: key.index, Level: ideGroupLevel(evidence),
			})
			if err != nil {
				return false, err
			}
			changed = changed || inserted != 0
			for _, id := range evidence.ids {
				inserted, err := q.AddAntigravityIDEGroupResponse(ctx, sqlcgen.AddAntigravityIDEGroupResponseParams{
					CascadeID: key.cascade, TrajectoryID: key.trajectory, Kind: key.kind, GroupIndex: key.index, ResponseID: id,
				})
				if err != nil {
					return false, err
				}
				changed = changed || inserted != 0
			}
		}
	}
	return changed, nil
}

func ideFactFromEvent(e model.UsageEvent) ideFact {
	return ideFact{
		tsSeconds: e.TS.Unix(), tsNanos: int64(e.TS.Nanosecond()),
		modelRaw: e.Model, modelIdentity: modelid.IdentityKey(e.Model), modelMissing: e.ModelMissing,
		input: e.InputTokens, output: e.OutputTokens, cacheWrite: e.CacheWriteTokens, cacheRead: e.CacheReadTokens,
	}
}

func ideFactFromRow(row Row) (ideFact, bool) {
	tokens, err := row.TokensParsed()
	if err != nil {
		return ideFact{}, false
	}
	return ideFact{
		tsSeconds: row.TsSeconds, tsNanos: row.TsNanos,
		modelRaw: row.ModelRaw, modelIdentity: row.ModelIdentity, modelMissing: row.ModelMissing != 0,
		input: tokens.Input, output: tokens.Output, cacheWrite: tokens.CacheWrite, cacheRead: tokens.CacheRead,
	}, true
}

func ideFactFromWrite(w EventWrite) ideFact {
	return ideFact{
		tsSeconds: w.TS.Unix(), tsNanos: int64(w.TS.Nanosecond()),
		modelRaw: w.ModelRaw, modelIdentity: w.ModelIdentity, modelMissing: w.ModelMissing,
		input: w.Tokens.Input, output: w.Tokens.Output, cacheWrite: w.Tokens.CacheWrite, cacheRead: w.Tokens.CacheRead,
	}
}

func classifyAntigravityIDERow(row Row, w EventWrite) WriteClass {
	if !nonempty(w.RecordID) || !sameText(row.RecordID, w.RecordID) {
		return Conflict
	}
	return classifyIDEFact(row, ideFactFromWrite(w))
}

func classifyIDEFact(row Row, current ideFact) WriteClass {
	old, ok := ideFactFromRow(row)
	if !ok {
		return Conflict
	}
	if old == current {
		return Unchanged
	}
	if old.modelMissing && old.modelRaw == model.UnknownModel && !current.modelMissing &&
		current.modelRaw != "" && !model.AntigravityIDE.IsUnknownModel(current.modelRaw) &&
		current.modelIdentity == modelid.IdentityKey(current.modelRaw) {
		old.modelRaw, old.modelIdentity, old.modelMissing = current.modelRaw, current.modelIdentity, false
		if old == current {
			return Update
		}
	}
	return Conflict
}

// CheckAntigravityIDECandidates is the read-only preflight used before the
// collector builds its write batch. It rejects whole sessions whose response
// facts or group evidence conflict with this round or durable history.
func (d *DB) CheckAntigravityIDECandidates(ctx context.Context, candidates []AntigravityIDECandidate) (map[SourceFileKey]bool, error) {
	snap, err := d.ReadSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	conflicts, err := checkAntigravityIDECandidates(ctx, snap.q, candidates)
	return conflicts, errors.Join(err, snap.Close())
}

func checkAntigravityIDECandidates(ctx context.Context, q *sqlcgen.Queries, candidates []AntigravityIDECandidate) (map[SourceFileKey]bool, error) {
	files := make([]SourceFileRecord, 0, len(candidates))
	for _, candidate := range candidates {
		files = append(files, SourceFileRecord{Key: candidate.File, AntigravityIDEGroups: candidate.Groups})
	}
	conflicts, err := antigravityIDEGroupConflicts(ctx, q, files)
	if err != nil {
		return nil, err
	}
	type candidateSet map[int]bool
	type batchEntry struct {
		facts map[ideFact]candidateSet
		ids   candidateSet
	}
	entries := make(map[string]*batchEntry)
	for index, candidate := range candidates {
		for _, event := range candidate.Events {
			if event.Agent != model.AntigravityIDE {
				return nil, fmt.Errorf(model.AntigravityIDEName+" 候选包含其它来源：%s", event.Agent)
			}
			scheme, value, ok := event.NativeIdentity()
			if !ok {
				conflicts[candidate.File] = true
				continue
			}
			key := scheme + "\x00" + value
			entry := entries[key]
			if entry == nil {
				entry = &batchEntry{facts: make(map[ideFact]candidateSet), ids: make(candidateSet)}
				entries[key] = entry
			}
			fact := ideFactFromEvent(event)
			set := entry.facts[fact]
			if set == nil {
				set = make(candidateSet)
				entry.facts[fact] = set
			}
			set[index] = true
			entry.ids[index] = true
		}
	}
	for key, entry := range entries {
		if len(entry.facts) != 1 {
			for index := range entry.ids {
				conflicts[candidates[index].File] = true
			}
			continue
		}
		var fact ideFact
		for candidateFact := range entry.facts {
			fact = candidateFact
			break
		}
		scheme, value, _ := splitCandidateKey(key)
		id, err := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: model.AntigravityIDE.String(), Scheme: scheme, Value: value})
		switch {
		case errors.Is(err, sql.ErrNoRows):
			continue
		case err != nil:
			return nil, err
		}
		row, err := q.GetEvent(ctx, id)
		if err != nil {
			return nil, err
		}
		if !nonempty(row.RecordID) || *row.RecordID != value || classifyIDEFact(Row(row), fact) == Conflict {
			for index := range entry.ids {
				conflicts[candidates[index].File] = true
			}
		}
	}
	return conflicts, nil
}

func splitCandidateKey(key string) (scheme, value string, ok bool) {
	for i := 0; i < len(key); i++ {
		if key[i] == 0 {
			return key[:i], key[i+1:], true
		}
	}
	return "", "", false
}
