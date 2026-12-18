package report

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/core/source/mimo"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

func (s *CollectionSnapshot) recordMiMoFault(kind SourceFaultKind, path string, n uint64, reason string) {
	if n == 0 {
		return
	}
	s.addMiMoFault(SourceFault{Kind: kind, Path: path, Actual: n, WarningText: fmt.Sprintf("Xiaomi MiMo · %s · %d", reason, n)})
}

func (s *CollectionSnapshot) addMiMoFault(f SourceFault) {
	s.mimoFaults = append(s.mimoFaults, f)
	s.Warnings = append(s.Warnings, CollectionWarning{Agent: model.MiMo, Message: f.WarningText})
}

type miMoSnapshot struct {
	priority int
	pending  *mimo.Snapshot
	file     history.SourceFileRecord
	parsed   mimo.Result
}

type miMoRound struct {
	batch      mimo.Batch
	staged     []miMoSnapshot
	ioErrors   uint64
	count      int
	bytes      int64
	generation uint64
	overBudget bool
}

func miMoPriority(row discovery.ResolvedRoot) int {
	best := 3
	for _, o := range row.Origins {
		if !o.Enabled {
			continue
		}
		switch o.Kind {
		case discovery.ManualOrigin:
			return 0
		case discovery.EnvOrigin:
			if o.EnvVar == "MIMOCODE_DB" {
				best = min(best, 1)
			} else {
				best = min(best, 2)
			}
		}
	}
	return best
}

// Hold every candidate until the aggregate budget and authority order are
// known. A failed budget must never checkpoint a prefix of this round.
func (r *miMoRound) capture(ctx context.Context, row discovery.ResolvedRoot, key history.SourceFileKey, path, root string, out *CollectionSnapshot) {
	if r.overBudget {
		return
	}
	snapshot, err := r.batch.Capture(ctx, path, root, mimo.MaxRoundBytes-r.bytes)
	if err != nil {
		r.failed(path, err, out)
		return
	}
	r.bytes += snapshot.StagedBytes()
	r.staged = append(r.staged, miMoSnapshot{priority: miMoPriority(row), pending: snapshot, file: history.SourceFileRecord{Key: key}})
}

func (r *miMoRound) failed(path string, err error, out *CollectionSnapshot) {
	out.RetryRequired = true
	r.ioErrors++
	var budget *mimo.BudgetError
	if errors.As(err, &budget) {
		r.overBudget = true
		r.staged = nil
		var prior int64
		switch {
		case budget.Unit == "events" && budget.Limit < mimo.MaxFileEvents:
			prior = int64(r.count)
		case budget.Unit == "bytes" && budget.Limit < mimo.MaxFileBytes:
			prior = r.bytes
		}
		actual, limit := uint64(prior+budget.Actual), uint64(prior+budget.Limit)
		out.addMiMoFault(SourceFault{Kind: FaultMiMoLimit, Path: path, Actual: actual, Limit: limit, Unit: budget.Unit,
			WarningText: fmt.Sprintf("Xiaomi MiMo 超过上限，本轮未入库（%d %s > %d，%s）", actual, budget.Unit, limit, path)})
	} else {
		out.addMiMoFault(SourceFault{Kind: FaultMiMoInvalid, Path: path, WarningText: fmt.Sprintf("Xiaomi MiMo 数据库暂时无法读取，已保留历史并将在下次重试（%s，%v）", path, err)})
	}
}

func (r *miMoRound) project(now time.Time, out *CollectionSnapshot) {
	for i := range r.staged {
		s := &r.staged[i]
		if s.pending == nil {
			continue
		}
		// Project charges the complete file. Reserve space for every other
		// captured projection, including the ones not yet resolved.
		r.bytes -= s.pending.StagedBytes()
		parsed, err := s.pending.Project(mimo.MaxRoundEvents-r.count, mimo.MaxRoundBytes-r.bytes)
		s.pending = nil
		if err != nil {
			r.failed(s.file.Key.Path, err, out)
			// Cross-file evidence has already been shared. A partial
			// set of results cannot safely be committed.
			r.staged = nil
			return
		}
		r.count += len(parsed.Events) + len(parsed.Imported) + len(parsed.Deferred)
		r.bytes += parsed.StagedBytes
		s.parsed = parsed
		success := timeutil.FormatTimestampUTC(now)
		s.file = history.SourceFileRecord{
			Key: s.file.Key, Fingerprint: *parsed.ContentSHA256, SizeBytes: parsed.SizeBytes,
			ContextRevision: mimo.ParseRevision + "|history:" + strconv.FormatUint(r.generation, 10),
			LastSuccessUTC:  &success, Stats: calcSourceStats(parsed.Stats),
		}
		if parsed.Pending+parsed.Stats.BadLines+parsed.Forks > 0 {
			out.RetryRequired = true
			s.file.Fingerprint = ""
		}
	}
	for _, s := range r.staged {
		out.miMoDiagnostics(s.file.Key.Path, s.parsed)
	}
}

func (out *CollectionSnapshot) miMoDiagnostics(path string, parsed mimo.Result) {
	out.recordMiMoFault(FaultMiMoPending, path, parsed.Pending, "待核对的结束步骤")
	bad := parsed.Stats.BadLines
	for _, issue := range []struct {
		kind   SourceFaultKind
		n      uint64
		reason string
	}{
		{FaultMiMoUsageMissing, parsed.UsageIssues[mimo.UsageMissing], "用量分项缺失"},
		{FaultMiMoUsageNegative, parsed.UsageIssues[mimo.UsageNegative], "用量为负数"},
		{FaultMiMoUsageInvalid, parsed.UsageIssues[mimo.UsageInvalid], "用量格式无效"},
		{FaultMiMoUsageOverflow, parsed.UsageIssues[mimo.UsageOverflow], "用量超出整数范围"},
		{FaultMiMoUsageTotal, parsed.UsageIssues[mimo.UsageTotalMismatch], "用量总数与分项不符"},
	} {
		out.recordMiMoFault(issue.kind, path, issue.n, issue.reason)
		bad -= issue.n
	}
	out.recordMiMoFault(FaultMiMoMalformed, path, bad, "异常记录")
	out.recordMiMoFault(FaultMiMoForks, path, parsed.Forks, "疑似分叉复制")
	out.recordMiMoFault(FaultMiMoUnverified, path, parsed.Unverified, "缺少步骤佐证")
	out.recordMiMoFault(FaultMiMoMax, path, parsed.MaxMode, "Max Mode 仅计已保存用量")
	out.recordMiMoFault(FaultMiMoDirs, path, parsed.MissingDirs, "缺少工作目录")
	out.recordMiMoFault(FaultMiMoModels, path, parsed.MissingModels, "缺少模型")
}

func (r *miMoRound) finish(known map[history.SourceFileKey]history.StoredSourceFile, refresh bool, events []model.UsageEvent, files []history.SourceFileRecord) ([]model.UsageEvent, []history.SourceFileRecord) {
	slices.SortFunc(r.staged, func(a, b miMoSnapshot) int {
		return cmp.Or(cmp.Compare(a.priority, b.priority), cmp.Compare(a.file.Key.Path, b.file.Key.Path))
	})
	for _, s := range r.staged {
		f := s.file
		old := known[f.Key]
		// Always read the protected main/WAL snapshot. Only suppress a replay
		// if both the projection and the corresponding history are unchanged.
		if len(r.staged) == 1 && !refresh && f.Fingerprint != "" && old.State == "present" && old.ContextRevision == f.ContextRevision && old.Fingerprint == f.Fingerprint {
			continue
		}
		files = append(files, f)
		events = append(events, s.parsed.Events...)
		events = append(events, s.parsed.Imported...)
		events = append(events, s.parsed.Deferred...)
	}
	return events, files
}
