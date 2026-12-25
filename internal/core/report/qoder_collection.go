package report

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/core/source/qoder"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

func isQoderAgent(app model.AgentKind) bool {
	return app == model.Qoder || app == model.QoderCN
}

func qoderTranscriptPath(statePath string) string {
	sessionDir := filepath.Dir(filepath.Clean(statePath))
	return filepath.Join(filepath.Dir(sessionDir), filepath.Base(sessionDir)+".jsonl")
}

func qoderStamp(path string, row discovery.ResolvedRoot, acceptanceRoot string) (fileStamp, string) {
	before := stampFile(path, row, acceptanceRoot)
	if !before.valid {
		return fileStamp{}, ""
	}
	transcript := qoderTranscriptPath(path)
	tStamp := stampFile(transcript, row, acceptanceRoot)
	return before, before.fingerprint(tStamp.fingerprint(""))
}

func qoderReadFault(err error) SourceFaultKind {
	switch {
	case errors.Is(err, qoder.ErrMasterKeyUnavailable):
		return FaultQoderKeyMissing
	case errors.Is(err, qoder.ErrDecryptionFailed):
		return FaultQoderDecryption
	case errors.Is(err, qoder.ErrProjectRootUnavailable):
		return FaultQoderProjectRoot
	case errors.Is(err, qoder.ErrAmbiguousUsage):
		return FaultQoderAmbiguous
	default:
		return FaultQoderMalformed
	}
}

func qoderFaultReason(kind SourceFaultKind) string {
	switch kind {
	case FaultQoderKeyMissing:
		return "未找到会话状态主密钥"
	case FaultQoderDecryption:
		return "会话状态解密失败"
	case FaultQoderProjectRoot:
		return "缺少项目目录信息，无法校验状态文件"
	case FaultQoderAmbiguous:
		return "状态文件包含多个用量段，无法安全归账"
	case FaultQoderConflict:
		return "会话副本存在冲突，保留已采信统计"
	default:
		return "会话状态文件无效或损坏"
	}
}

func (s *CollectionSnapshot) addQoderFault(app model.AgentKind, path string, kind SourceFaultKind) {
	reason := qoderFaultReason(kind)
	msg := fmt.Sprintf("%s · %s (%s)", sourceDisplayName(app), reason, path)
	fault := SourceFault{Kind: kind, Path: path, WarningText: msg}
	switch app {
	case model.Qoder:
		s.qoderFaults = append(s.qoderFaults, fault)
	case model.QoderCN:
		s.qoderCNFaults = append(s.qoderCNFaults, fault)
	}
	s.Warnings = append(s.Warnings, CollectionWarning{Agent: app, Message: msg})
}

func collectQoderFile(
	ctx context.Context,
	row discovery.ResolvedRoot,
	rootKey, path, keyPath string,
	keys *qoder.KeyRing,
	opts SummaryOptions,
	now time.Time,
	rev string,
) (model.UsageEvent, bool, *history.SourceFileRecord, source.CollectStats, SourceFaultKind, error) {
	var stats source.CollectStats
	qapp, err := qoder.AppFromAgent(row.App)
	if err != nil {
		return model.UsageEvent{}, false, nil, stats, FaultQoderMalformed, err
	}
	if err := acceptance.RecordPath("source_file_read", path, map[string]any{"agent": row.App.String()}); err != nil {
		stats.IOErrors = 1
		return model.UsageEvent{}, false, nil, stats, FaultQoderMalformed, err
	}
	before, fpBefore := qoderStamp(path, row, opts.AcceptanceRoot)
	sess, err := qoder.DecryptSessionFile(ctx, qapp, path, "", opts.AcceptanceRoot, keys)
	if err != nil {
		stats.IOErrors = 1
		return model.UsageEvent{}, false, nil, stats, qoderReadFault(err), err
	}
	ev, hasUsage, perr := qoder.ParseSession(sess)
	stats.LinesSeen = 1
	if perr != nil {
		stats.IOErrors = 1
		return model.UsageEvent{}, false, nil, stats, FaultQoderMalformed, perr
	}
	after, fpAfter := qoderStamp(path, row, opts.AcceptanceRoot)
	if !before.valid || !after.valid || fpBefore == "" || fpBefore != fpAfter {
		stats.IOErrors = 1
		return model.UsageEvent{}, false, nil, stats, FaultQoderMalformed, errors.New("采集期间 Qoder 会话文件发生变化")
	}
	if !hasUsage {
		stats.SkippedZeroUsage = 1
	} else {
		stats.Events = 1
		ev.SourcePath = keyPath
	}
	success := timeutil.FormatTimestampUTC(now)
	key := history.SourceFileKey{App: row.App, Root: rootKey, Path: keyPath}
	rec := &history.SourceFileRecord{
		Key:             key,
		Fingerprint:     fpAfter,
		SizeBytes:       after.size,
		MTimeMS:         after.mtime,
		ContextRevision: rev,
		LastSuccessUTC:  &success,
		Stats:           calcSourceStats(stats),
	}
	return ev, hasUsage, rec, stats, "", nil
}

func prepareQoderKeysForRoot(ctx context.Context, app model.AgentKind, opts SummaryOptions) (*qoder.KeyRing, error) {
	qapp, err := qoder.AppFromAgent(app)
	if err != nil {
		return nil, err
	}
	scope := qoder.LocalInstallation
	if strings.TrimSpace(opts.AcceptanceRoot) != "" {
		scope = qoder.AcceptanceFixture
	}
	return qoder.PrepareKeyRing(ctx, qapp, scope, opts.AcceptanceRoot)
}
