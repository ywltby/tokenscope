package report

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/core/source/zcode"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

type zcodeRound struct {
	order             []int
	files             []string
	historyGeneration uint64
	remainingEvents   int
	remainingBytes    int64
}

func newZCodeRound(stage sourceClaims) zcodeRound {
	r := zcodeRound{remainingEvents: zcode.MaxRoundEvents, remainingBytes: zcode.MaxRoundBytes}
	var slots []int
	for i, row := range stage.Resolved.Roots {
		r.order = append(r.order, i)
		if row.App == model.ZCode {
			slots = append(slots, i)
			r.files = append(r.files, stage.Attribution.FilesByRoot[i]...)
		}
	}
	ordered := append([]int(nil), slots...)
	sort.SliceStable(ordered, func(a, b int) bool {
		left, right := stage.Resolved.Roots[ordered[a]], stage.Resolved.Roots[ordered[b]]
		l, r := zcodePriority(left), zcodePriority(right)
		if l != r {
			return l < r
		}
		return strings.ToLower(left.DiscoveryPath()) < strings.ToLower(right.DiscoveryPath())
	})
	for i, slot := range slots {
		r.order[slot] = ordered[i]
	}
	return r
}

func zcodePriority(row discovery.ResolvedRoot) int {
	best := 2
	for _, origin := range row.Origins {
		if !origin.Enabled {
			continue
		}
		if origin.Kind == discovery.EnvOrigin {
			return 0
		}
		if origin.Kind == discovery.DefaultOrigin {
			best = 1
		}
	}
	return best
}

type zcodeRead struct {
	zcode.Result
	digest string
}

func (r *zcodeRound) read(ctx context.Context, path string, key history.SourceFileKey, old history.StoredSourceFile, opts SummaryOptions, now time.Time) (zcodeRead, *history.SourceFileRecord, error) {
	var read zcodeRead
	var err error
	read.Result, err = zcode.Read(ctx, path, opts.AcceptanceRoot, r.remainingEvents, r.remainingBytes)
	if err != nil {
		read.Stats.IOErrors++
		return read, nil, err
	}
	read.digest = *read.ContentSHA256
	// A matching ledger only skips adjudication if it was checked against
	// the same history. Record the generation before writes: an owner may
	// correct a fact later in this round, after an equal replica was seen.
	revision := zcode.ParseRevision + "|history:" + strconv.FormatUint(r.historyGeneration, 10)
	if len(r.files) == 1 && !opts.Refresh && !read.Running && old.State == "present" &&
		old.ContextRevision == revision && old.Fingerprint == read.digest {
		read.Events = nil
		return read, nil, nil
	}
	r.remainingEvents -= len(read.Events)
	r.remainingBytes -= read.StagedBytes
	fp := read.digest
	if read.Running {
		fp = ""
	}
	success := timeutil.FormatTimestampUTC(now)
	rec := &history.SourceFileRecord{Key: key, Fingerprint: fp, SizeBytes: read.SizeBytes, ContextRevision: revision, LastSuccessUTC: &success, Stats: calcSourceStats(read.Stats)}
	return read, rec, nil
}

func zcodeReadFault(err error) SourceFaultKind {
	switch {
	case errors.Is(err, sqliteengine.ErrSharingViolation), errors.Is(err, sqliteengine.ErrHotJournal):
		return FaultZCodeBusy
	case errors.Is(err, zcode.ErrMissingLedger):
		return FaultZCodeNoLedger
	case errors.Is(err, zcode.ErrStageLimit):
		return FaultZCodeLimit
	default:
		return FaultZCodeInvalid
	}
}

// IsZCodeRuntime describes faults produced by a collection, not discovery.
func (k SourceFaultKind) IsZCodeRuntime() bool {
	switch k {
	case FaultZCodeBusy, FaultZCodeNoLedger, FaultZCodeLimit, FaultZCodeInvalid, FaultZCodeConflict, FaultZCodePartial, FaultZCodeLegacySession:
		return true
	default:
		return false
	}
}

func (s *CollectionSnapshot) addZCodeFault(path string, kind SourceFaultKind, cause error) {
	fault := SourceFault{Kind: kind, Path: path}
	var message string
	switch kind {
	case FaultZCodeBusy:
		message = "来源占用，稍后补采"
	case FaultZCodeNoLedger:
		message = "此库没有请求账本，早期会话可能缺失"
	case FaultZCodeLimit:
		var stage *zcode.StageLimitError
		if errors.As(cause, &stage) {
			fault.Actual, fault.Limit, fault.Unit = uint64(stage.Actual), uint64(stage.Limit), stage.Unit
		}
		message = "超过用量暂存预算"
		if fault.Unit != "" {
			message = fmt.Sprintf("%s（%d %s，上限 %d）", message, fault.Actual, fault.Unit, fault.Limit)
		}
	case FaultZCodePartial:
		message = "部分用量行字段无效，已统计其余请求"
	case FaultZCodeConflict:
		message = "请求证据冲突，保留已采信来源"
	default:
		message = "数据库或请求表无法读取"
	}
	s.recordZCodeFault(fault, message)
}

func (s *CollectionSnapshot) recordZCodeFault(fault SourceFault, message string) {
	fault.WarningText = fmt.Sprintf("ZCode %s：%s", fault.Path, message)
	s.zcodeFaults = append(s.zcodeFaults, fault)
	s.Warnings = append(s.Warnings, CollectionWarning{Agent: model.ZCode, Message: fault.WarningText})
	s.RetryRequired = true
}

// SourceStatuses adds the last collection's runtime diagnoses for the
// currently selected files without opening a usage database from settings.
func (s *Service) SourceStatuses(ctx context.Context, opts SummaryOptions) ([]SourceStatus, error) {
	opts, err := opts.withSourceScope()
	if err != nil {
		return nil, err
	}
	// Pair this discovery walk with the runtime state at its start. A
	// newer collection may know about a source this walk did not see.
	var revision, noticeRevision uint64
	var faults []SourceFault
	s.mu.Lock()
	if opts.DataDir == s.zcodeStatusDir {
		revision, faults = s.zcodeRuntimeRevision, slices.Clone(s.zcodeFaults)
		noticeRevision = s.zcodeNoticeRevision
	}
	s.mu.Unlock()
	stage, err := listSourceClaims(ctx, resolvedSources(opts), opts.AcceptanceRoot)
	if err != nil {
		return nil, err
	}
	rows := BuildSourceStatuses(opts.Settings, stage.Resolved, stage.Attribution.Observations)
	if revision == 0 {
		return rows, nil
	}
	for i := range rows {
		if rows[i].Agent != model.ZCode {
			continue
		}
		s.observeZCodeDiscovery(ctx, opts.DataDir, noticeRevision, rows[i])
		rows[i].ZCodeRuntimeRevision = revision
		if !rows[i].Enabled {
			continue
		}
		for _, fault := range faults {
			for _, root := range stage.Resolved.Roots {
				if root.App == model.ZCode && root.SelectedForCollection() && strings.EqualFold(filepath.Clean(fault.Path), filepath.Clean(root.DiscoveryPath())) {
					rows[i].Diagnostics = append(rows[i].Diagnostics, fault)
					break
				}
			}
		}
	}
	return rows, nil
}
