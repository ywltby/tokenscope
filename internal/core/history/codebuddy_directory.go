package history

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
)

// The source key does not encode directories. Preserve the pre-tie directory
// before a different, actually read source wins. Otherwise a temporary
// winner can overwrite the only record of the older context before a lower
// copy supplies enough metering evidence to recover a higher historical key.
type codeBuddyDirectories struct {
	Project, Initial, CWD *string
}

func codeBuddyDirectoryMetaKey(id int64) string {
	return "codebuddy_directory_baseline:" + strconv.FormatInt(id, 10)
}

func codeBuddyRowDirectory(row Row) codeBuddyDirectories {
	return codeBuddyDirectories{row.ProjectKey, row.SessionInitialCwd, row.EventCwd}
}

func (d codeBuddyDirectories) apply(w *EventWrite) {
	w.ProjectKey, w.SessionInitialCWD, w.EventCWD = d.Project, d.Initial, d.CWD
}

func readCodeBuddyDirectory(ctx context.Context, q *sqlcgen.Queries, id int64) (*codeBuddyDirectories, error) {
	raw, err := q.GetMeta(ctx, codeBuddyDirectoryMetaKey(id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// Distinguish an absent baseline from an unusable saved one. The
	// latter cannot authorize borrowing the current (possibly temporary)
	// directory. The writer always includes all three fields, including nulls.
	var fields struct{ Project, Initial, CWD json.RawMessage }
	if json.Unmarshal([]byte(raw), &fields) != nil {
		return &codeBuddyDirectories{}, nil
	}
	var directory codeBuddyDirectories
	if json.Unmarshal(fields.Project, &directory.Project) != nil ||
		json.Unmarshal(fields.Initial, &directory.Initial) != nil ||
		json.Unmarshal(fields.CWD, &directory.CWD) != nil {
		return &codeBuddyDirectories{}, nil
	}
	return &directory, nil
}

func codeBuddyStoredPayload(row Row, at time.Time, tokens model.TokenCounts) EventWrite {
	return EventWrite{
		App: model.CodeBuddyCLI, EventKey: row.EventKey, Precedence: NativeLog,
		TS: at, ObservedAt: time.Unix(row.ObservedAtSeconds, row.ObservedAtNanos),
		ModelRaw: row.ModelRaw, ModelIdentity: row.ModelIdentity, SessionID: row.SessionID, RecordID: row.RecordID,
		ProjectKey: row.ProjectKey, SessionInitialCWD: row.SessionInitialCwd, EventCWD: row.EventCwd, Tokens: tokens,
	}
}

func selectCodeBuddyDirectory(ctx context.Context, q *sqlcgen.Queries, row Row, payload *EventWrite,
	meta *codeBuddyMetaUpdate, rank int, previousKey string, actual bool) error {
	current := codeBuddyRowDirectory(row)
	// A newer or larger fact starts a new tier. A portable metering
	// proof can inherit the old baseline, but never carries a new directory.
	meta.resetDirectory = rank > 0
	if actual && (rank != 0 || previousKey == meta.after) {
		return nil
	}
	original, err := readCodeBuddyDirectory(ctx, q, row.ID)
	if err != nil {
		return err
	}
	if actual {
		if original == nil {
			meta.saveDirectory = &current
		}
		return nil
	}
	if original == nil {
		// An earlier release may already have replaced the original
		// directory. The history digest cannot reconstruct it.
		original = &current
	}
	original.apply(payload)
	return nil
}

func saveCodeBuddyDirectory(ctx context.Context, q *sqlcgen.Queries, id int64, update codeBuddyMetaUpdate) error {
	key := codeBuddyDirectoryMetaKey(id)
	if update.resetDirectory {
		return q.DeleteMeta(ctx, key)
	}
	if update.saveDirectory != nil {
		raw, err := json.Marshal(update.saveDirectory)
		if err != nil {
			return err
		}
		return q.UpsertMeta(ctx, sqlcgen.UpsertMetaParams{Key: key, Value: string(raw)})
	}
	return nil
}
