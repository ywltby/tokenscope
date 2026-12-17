package antigravity

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ncruces/go-sqlite3"
	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/core/source/projectpath"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
)

const (
	workspaceFile    = "conversation_summaries.db"
	workspaceByteCap = 64 * 1024 * 1024
	workspaceQuery   = "SELECT conversation_id, workspace_uris FROM conversation_summaries"
)

// WorkspaceState is separate from whether a particular session has a mapping.
type WorkspaceState string

const (
	WorkspaceMissing  WorkspaceState = "missing"
	WorkspaceLoaded   WorkspaceState = "loaded"
	WorkspaceUnusable WorkspaceState = "unusable"
	WorkspaceBlocked  WorkspaceState = "blocked-by-acceptance"
)

// WorkspaceMapping is immutable once frozen for a collection or query.
type WorkspaceMapping struct {
	state    WorkspaceState
	projects map[string]string
	revision string
	reason   string
}

var noWorkspace = newWorkspace(WorkspaceMissing, nil, "")

// MissingWorkspace does not attempt a capture, and is safe for discovery-only use.
func MissingWorkspace() *WorkspaceMapping { return noWorkspace }

func (m *WorkspaceMapping) State() WorkspaceState {
	if m == nil {
		return WorkspaceMissing
	}
	return m.state
}

func (m *WorkspaceMapping) Project(session string) (string, bool) {
	if m == nil {
		return "", false
	}
	p, ok := m.projects[session]
	return p, ok
}

func (m *WorkspaceMapping) Revision() string {
	if m == nil {
		return noWorkspace.revision
	}
	return m.revision
}

func (m *WorkspaceMapping) Diagnostic() string {
	if m == nil {
		return ""
	}
	return m.reason
}

func (m *WorkspaceMapping) SourceReadsBlocked() bool { return m.State() == WorkspaceBlocked }

// String deliberately excludes source paths and IDs.
func (m *WorkspaceMapping) String() string {
	count := 0
	if m != nil {
		count = len(m.projects)
	}
	return fmt.Sprintf("Antigravity workspace mapping (%s, %d projects)", m.State(), count)
}

func newWorkspace(state WorkspaceState, projects map[string]string, reason string) *WorkspaceMapping {
	h := sha256.New()
	tag := state
	if state == WorkspaceBlocked {
		tag = WorkspaceUnusable
	}
	hashWorkspacePart(h, string(tag))
	keys := make([]string, 0, len(projects))
	for session := range projects {
		keys = append(keys, session)
	}
	sort.Strings(keys)
	for _, session := range keys {
		hashWorkspacePart(h, session)
		hashWorkspacePart(h, projects[session])
	}
	return &WorkspaceMapping{state: state, projects: projects, revision: hex.EncodeToString(h.Sum(nil)), reason: reason}
}

func hashWorkspacePart(h hash.Hash, s string) {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(s)))
	_, _ = h.Write(length[:])
	_, _ = io.WriteString(h, s)
}

type workspaceCacheEntry struct {
	digest  string
	mapping *WorkspaceMapping
}

var workspaceCache = struct {
	sync.Mutex
	entries map[string]workspaceCacheEntry
}{entries: make(map[string]workspaceCacheEntry)}

// LoadWorkspace freezes the optional index of an already selected source.
// The standalone freeze path uses the same acceptance guard as collection.
func LoadWorkspace(root, acceptanceRoot string) *WorkspaceMapping {
	trace := map[string]any{"agent": model.AntigravityCLI.String()}
	if acceptanceRoot != "" {
		if _, err := discovery.ScopedPath(root, acceptanceRoot); err != nil {
			if missingScopedWorkspace(root, acceptanceRoot, err) {
				// A nonexistent branch has no source to open, but the legacy
				// trace records it as an allowed attempt under the fixture.
				if acceptance.RecordPath("source_root_read", root, trace) == nil {
					return MissingWorkspace()
				}
				return blockedWorkspace()
			}
			// Trace the denied operation without probing its attempted path.
			path, absErr := filepath.Abs(root)
			if absErr == nil {
				trace["path"] = path
				_ = acceptance.Record("source_root_read", trace)
			}
			return blockedWorkspace()
		}
	}
	if err := acceptance.RecordPath("source_root_read", root, trace); err != nil {
		return blockedWorkspace()
	}
	return loadWorkspaceWith(func() (*WorkspaceMapping, error) {
		return loadWorkspaceOnce(root)
	}, time.Sleep)
}

func missingScopedWorkspace(path, acceptanceRoot string, scopeErr error) bool {
	if !errors.Is(scopeErr, fs.ErrNotExist) {
		return false
	}
	relative, err := filepath.Rel(acceptanceRoot, path)
	if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return false
	}
	// Distinguish an ordinary descendant that disappeared from a missing
	// acceptance boundary, without opening the rejected source path at all.
	_, err = discovery.ScopedPath(acceptanceRoot, acceptanceRoot)
	return err == nil
}

func blockedWorkspace() *WorkspaceMapping {
	return newWorkspace(WorkspaceBlocked, nil, "Antigravity CLI 验收来源未通过隔离检查，已跳过读取")
}

func loadWorkspaceWith(attempt func() (*WorkspaceMapping, error), sleep func(time.Duration)) *WorkspaceMapping {
	for _, delay := range [...]time.Duration{50 * time.Millisecond, 150 * time.Millisecond} {
		mapping, err := attempt()
		if !errors.Is(err, sqliteengine.ErrSharingViolation) {
			return finishWorkspaceLoad(mapping, err)
		}
		// FreezeReadOnly has already released all guards, including the main
		// file and ancestor guards when the error came from a sidecar.
		sleep(delay)
	}
	return finishWorkspaceLoad(attempt())
}

const (
	workspaceOpened   = "Antigravity CLI SQLite snapshot is unusable"
	workspaceContent  = "Antigravity CLI 工作区索引的 SQLite 内容不可用"
	workspaceTooLarge = "Antigravity CLI 工作区索引与 WAL 超过 64 MiB 读取上限"
)

type workspaceFailure struct{ reason string }

func (err workspaceFailure) Error() string { return err.reason }

func finishWorkspaceLoad(mapping *WorkspaceMapping, err error) *WorkspaceMapping {
	var failure workspaceFailure
	var reason string
	switch {
	case err == nil:
		return mapping
	case errors.Is(err, sqliteengine.ErrSharingViolation):
		reason = "Antigravity CLI 工作区索引正被写入占用，本次未能更新项目归属，用量已统计"
	case errors.Is(err, fs.ErrNotExist):
		return MissingWorkspace()
	case errors.As(err, &failure):
		reason = failure.reason
	case errors.Is(err, sqliteengine.ErrHotJournal):
		reason = "Antigravity CLI 工作区索引存在未清理的回滚日志"
	case errors.Is(err, sqliteengine.ErrSnapshotTooLarge):
		reason = workspaceTooLarge
	case errors.Is(err, sqliteengine.ErrInvalidWAL):
		reason = "Antigravity CLI 工作区索引 WAL 格式或校验和无效"
	case errors.Is(err, sqliteengine.ErrInvalidSnapshot):
		reason = "Antigravity CLI 工作区索引主库页格式无效"
	case runtime.GOOS != "windows":
		reason = "当前平台无法取得 Antigravity CLI 工作区索引的只读保护"
	case errors.Is(err, sqliteengine.ErrUnsafeSnapshot):
		reason = "Antigravity CLI 工作区索引或边车不是独立常规文件，已跳过项目归属更新"
	case errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF):
		reason = "Antigravity CLI 工作区索引读取失败"
	default:
		reason = "Antigravity CLI 工作区索引无法取得只读保护"
	}
	return newWorkspace(WorkspaceUnusable, nil, reason)
}

func loadWorkspaceOnce(root string) (*WorkspaceMapping, error) {
	frozen, err := sqliteengine.FreezeReadOnly(filepath.Join(root, workspaceFile), workspaceByteCap, sqliteengine.FreezeOptions{AllowLiveWAL: true})
	if err != nil {
		return nil, err
	}
	key, digest := frozen.Key(), frozen.Digest()
	workspaceCache.Lock()
	cached, ok := workspaceCache.entries[key]
	workspaceCache.Unlock()
	if ok && cached.digest == digest {
		return cached.mapping, nil
	}

	snapshot, err := frozen.Open()
	if err != nil {
		switch {
		case errors.Is(err, sqliteengine.ErrSnapshotTooLarge):
			return nil, workspaceFailure{"Antigravity CLI 工作区索引回放后的映像超过 64 MiB"}
		case errors.Is(err, sqliteengine.ErrInvalidSnapshot):
			return nil, err
		default:
			return nil, workspaceFailure{workspaceOpened}
		}
	}
	projects, queryErr := readWorkspaceColumns(snapshot)
	if closeErr := snapshot.Close(); queryErr != nil || closeErr != nil {
		return nil, workspaceFailure{workspaceContent}
	}
	mapping := newWorkspace(WorkspaceLoaded, projects, "")
	workspaceCache.Lock()
	workspaceCache.entries[key] = workspaceCacheEntry{digest, mapping}
	workspaceCache.Unlock()
	return mapping, nil
}

func readWorkspaceColumns(snapshot *sqliteengine.Snapshot) (map[string]string, error) {
	projects := make(map[string]string)
	conflicts := make(map[string]bool)
	err := snapshot.ForEachRow(workspaceQuery, nil, func(stmt *sqlite3.Stmt) error {
		// ColumnText itself would coerce integer and BLOB values to text.
		if stmt.ColumnType(0) != sqlite3.TEXT || stmt.ColumnType(1) != sqlite3.TEXT {
			return nil
		}
		session := stmt.ColumnText(0)
		if session == "" || !utf8.ValidString(session) || conflicts[session] {
			return nil
		}
		project, ok := workspaceProject(stmt.ColumnRawText(1))
		if !ok {
			return nil
		}
		if prev, seen := projects[session]; seen && prev != project {
			delete(projects, session)
			conflicts[session] = true
		} else {
			projects[session] = project
		}
		return nil
	})
	return projects, err
}

func workspaceProject(raw []byte) (string, bool) {
	var values []any
	if !jsontext.Value(raw).IsValid(jsontext.AllowDuplicateNames(true)) || json.Unmarshal(raw, &values) != nil {
		return "", false
	}
	for _, value := range values {
		uri, ok := value.(string)
		if !ok || len(uri) < 5 || !strings.EqualFold(uri[:5], "file:") {
			continue
		}
		if project, ok := projectpath.Normalize(uri); ok {
			return project, true
		}
	}
	return "", false
}
