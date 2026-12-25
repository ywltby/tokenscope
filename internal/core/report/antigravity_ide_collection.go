package report

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source"
	"github.com/ywltby/tokenscope/internal/core/source/antigravityide"
)

const LegacyIDEUnavailable = "无法确认本机已安装 " + model.AntigravityIDEName + "，已跳过本轮读取。已保存的历史不受影响。"

func prepareIDEReader(ctx context.Context, opts SummaryOptions) (context.Context, error) {
	scope := antigravityide.LocalInstallation
	if opts.AcceptanceRoot != "" {
		scope = antigravityide.AcceptanceFixture
	} else if opts.SourcePlans != nil {
		scope = antigravityide.InjectedOnly
	}
	return antigravityide.PrepareReader(ctx, scope)
}

func readAntigravityIDEFile(ctx context.Context, path, cached string) (source.FileParse, bool, error) {
	name := filepath.Base(path)
	cascade := antigravityide.SessionName(name)
	if cascade == "" {
		return source.FileParse{}, false, fmt.Errorf(model.AntigravityIDEName + " 会话文件名不在读取范围内")
	}
	var parsed source.FileParse
	digest, hit, err := antigravityide.ReadConversation(ctx, path, cached, func(raw []byte) error {
		head, rows, groups, err := antigravityide.ParseConversation(ctx, cascade, raw)
		if err != nil {
			return err
		}
		project := head.Project
		if project == "" {
			project = model.UnknownProject
		}
		events := make([]model.UsageEvent, 0, len(rows))
		for _, row := range rows {
			name := row.Model
			missing := name == ""
			if missing {
				name = model.UnknownModel
			}
			events = append(events, model.UsageEvent{
				TS: row.CreatedAt, Agent: model.AntigravityIDE, Model: name, ModelMissing: missing,
				SessionID: row.Group.CascadeID, RecordID: row.ID, Project: project,
				SourcePath: normalizePathKey(path), InputTokens: row.Counts.Input, OutputTokens: row.Counts.Output,
				CacheWriteTokens: row.Counts.CacheWrite, CacheReadTokens: row.Counts.CacheRead,
			})
		}
		parsed = source.FileParse{
			Events: events, AntigravityIDEGroups: groups,
			Stats: source.CollectStats{Events: uint64(len(events))},
		}
		return nil
	})
	if err != nil {
		return source.FileParse{Stats: source.CollectStats{IOErrors: 1}}, false, err
	}
	parsed.ContentSHA256 = &digest
	return parsed, hit, nil
}
