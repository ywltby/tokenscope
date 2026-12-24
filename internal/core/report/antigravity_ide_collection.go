package report

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source"
	"github.com/ywltby/tokenscope/internal/core/source/antigravityide"
)

// antigravityIDEHash reads one stable file without decoding it so the cache
// can fast-forward unchanged conversations. The stored fingerprint includes
// this digest in addition to the ordinary stat stamp.
func antigravityIDEHash(ctx context.Context, path string) (string, error) {
	var digest string
	err := antigravityide.WithStableFile(ctx, path, antigravityide.MaxFileBytes, func(raw []byte) error {
		sum := sha256.Sum256(raw)
		digest = hex.EncodeToString(sum[:])
		return nil
	})
	return digest, err
}

func parseAntigravityIDEFile(ctx context.Context, path string) (source.FileParse, error) {
	name := filepath.Base(path)
	cascade := antigravityide.SessionName(name)
	if cascade == "" {
		return source.FileParse{}, fmt.Errorf("旧版 Antigravity IDE 会话文件名不在读取范围内")
	}
	var parsed source.FileParse
	var digest string
	err := antigravityide.WithStableFile(ctx, path, antigravityide.MaxFileBytes, func(raw []byte) error {
		sum := sha256.Sum256(raw)
		digest = hex.EncodeToString(sum[:])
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
			Events: events, AntigravityIDEGroups: groups, ContentSHA256: &digest,
			Stats: source.CollectStats{Events: uint64(len(events))},
		}
		return nil
	})
	if err != nil {
		return source.FileParse{Stats: source.CollectStats{IOErrors: 1}}, err
	}
	return parsed, nil
}
