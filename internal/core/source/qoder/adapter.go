package qoder

import (
	"context"
	"errors"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source"
)

// Adapter is shared by the selected roots of one application for one scan.
type Adapter struct {
	app            App
	acceptanceRoot string
	keys           *KeyRing
}

func NewAdapter(agent model.AgentKind, acceptanceRoot string) (*Adapter, error) {
	app, err := AppFromAgent(agent)
	if err != nil {
		return nil, err
	}
	return &Adapter{app: app, acceptanceRoot: acceptanceRoot}, nil
}

// FileResult has a checkpoint only for a stable, successfully parsed input.
type FileResult struct {
	source.FileParse
	Cached      bool
	Fingerprint string
	SizeBytes   uint64
	MTimeMS     int64
}

func failedFile(err error) (FileResult, error) {
	var result FileResult
	switch {
	case errors.Is(err, ErrMalformedState), errors.Is(err, ErrAmbiguousUsage), errors.Is(err, ErrUsageUnavailable):
		result.Stats.LinesSeen, result.Stats.BadLines = 1, 1
	default:
		result.Stats.IOErrors = 1
	}
	return result, err
}

// ParseFile checks the previous checkpoint before requesting any runtime access.
func (a *Adapter) ParseFile(ctx context.Context, projectsRoot, path, cached string) (FileResult, error) {
	if err := ctx.Err(); err != nil {
		return FileResult{}, err
	}
	in, err := openSession(path, projectsRoot, a.acceptanceRoot)
	if err != nil {
		return failedFile(err)
	}
	defer in.close()
	if cached != "" && in.matches(cached) {
		return FileResult{Cached: true, Fingerprint: cached}, nil
	}
	if err := acceptance.RecordPath("source_file_read", path, map[string]any{"agent": string(a.app)}); err != nil {
		return failedFile(err)
	}
	session, err := a.read(ctx, in, "")
	if err != nil {
		return failedFile(err)
	}
	event, ok, err := ParseSession(session)
	if err != nil {
		return failedFile(errors.Join(ErrMalformedState, err))
	}
	result := FileResult{
		Fingerprint: in.fingerprint(),
		SizeBytes:   uint64(in.state.before.Size()),
		MTimeMS:     in.state.before.ModTime().UnixMilli(),
	}
	result.Stats.LinesSeen = 1
	if ok {
		result.Events = []model.UsageEvent{event}
		result.Stats.Events = 1
	} else {
		result.Stats.SkippedZeroUsage = 1
	}
	return result, nil
}
