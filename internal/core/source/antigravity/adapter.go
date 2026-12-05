package antigravity

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/core/fsutil"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
)

const transcriptName = "transcript.jsonl"
const generatedDir = ".system_generated"
const logsDir = "logs"

var errSourceDenied = errors.New("Antigravity CLI 来源未通过隔离或目录检查")

// Adapter binds one configured root and one frozen workspace projection.
// Construct with MissingWorkspace for discovery that must not open a database.
type Adapter struct {
	root, brain, acceptanceRoot string
	workspace                   *WorkspaceMapping
}

func NewAdapter(root, acceptanceRoot string, workspace *WorkspaceMapping) *Adapter {
	brain := root
	if !strings.EqualFold(filepath.Base(root), "brain") {
		brain = filepath.Join(root, "brain")
	}
	if workspace == nil {
		workspace = MissingWorkspace()
	}
	return &Adapter{root: root, brain: brain, acceptanceRoot: acceptanceRoot, workspace: workspace}
}

func (a *Adapter) Root() string                { return a.root }
func (a *Adapter) ContextRevision() string     { return a.workspace.Revision() }
func (a *Adapter) WorkspaceDiagnostic() string { return a.workspace.Diagnostic() }

func (a *Adapter) canonical(path string) (string, error) {
	if a.acceptanceRoot != "" {
		return discovery.ScopedPath(path, a.acceptanceRoot)
	}
	return discovery.CanonicalPath(path)
}

func (a *Adapter) checkRoot() error {
	if a.root == "" || a.workspace.SourceReadsBlocked() {
		return errSourceDenied
	}
	if a.acceptanceRoot != "" {
		if _, err := a.canonical(a.root); err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				_ = acceptance.Record("source_root_read", map[string]any{"path": a.root, "agent": model.AntigravityCLI.String()})
			}
			return err
		}
	}
	return nil
}

func (a *Adapter) currentRootSelected() bool {
	resolved, err := a.canonical(a.root)
	return err == nil && resolved == a.root
}

func (a *Adapter) sessionID(path string) (string, bool) {
	// Unlike filepath.Rel, Rust's component prefix does not fold parents
	// before verifying the four-component transcript layout.
	for _, part := range strings.FieldsFunc(path, func(r rune) bool { return r < 128 && os.IsPathSeparator(byte(r)) }) {
		if part == ".." {
			return "", false
		}
	}
	relative, err := filepath.Rel(a.brain, path)
	if err != nil || !filepath.IsLocal(relative) {
		return "", false
	}
	parts := strings.Split(relative, string(filepath.Separator))
	if len(parts) != 4 || parts[0] == "" || !utf8.ValidString(parts[0]) ||
		parts[1] != generatedDir || parts[2] != logsDir || parts[3] != transcriptName {
		return "", false
	}
	return parts[0], true
}

func (a *Adapter) ordinaryPath(path string, dir bool) (bool, error) {
	info, err := fsutil.InspectNoFollow(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Reparse {
		return false, errSourceDenied
	}
	return info.IsDir == dir, nil
}

func (a *Adapter) checkedTranscript(path string) (bool, error) {
	logs := filepath.Dir(path)
	generated := filepath.Dir(logs)
	conversation := filepath.Dir(generated)
	if a.brain != a.root {
		if ok, err := a.ordinaryPath(a.brain, true); err != nil || !ok {
			return false, err
		}
	}
	for _, dir := range []string{conversation, generated, logs} {
		if ok, err := a.ordinaryPath(dir, true); err != nil || !ok {
			return false, err
		}
	}
	return a.ordinaryPath(path, false)
}

func (a *Adapter) readDir(path string) ([]os.DirEntry, error) {
	if a.acceptanceRoot != "" {
		return discovery.ReadScopedDirectory(path, a.acceptanceRoot)
	}
	return os.ReadDir(path)
}

func (a *Adapter) Discover(ledger *discovery.DirVisitLedger) (out discovery.WalkResult) {
	if a.checkRoot() != nil {
		return out
	}
	if ledger == nil {
		ledger = discovery.NewDirVisitLedger(false)
	}
	// This walk only looks at the selected brain directory's immediate
	// session entries and never enumerates an arbitrary recursive subtree.
	isDir, err := a.ordinaryRootDir()
	if err != nil || !isDir {
		return out
	}
	enter := func(path string) bool {
		key, err := a.canonical(path)
		if err != nil {
			return false
		}
		fresh, prior := ledger.EnterRoot(key, model.AntigravityCLI)
		if !fresh && prior != model.AntigravityCLI {
			out.Diagnostics = append(out.Diagnostics, fmt.Sprintf("Antigravity CLI 来源与 %s 重叠，本轮跳过该根", prior))
		}
		return fresh
	}
	if !enter(a.root) {
		return out
	}
	if a.brain != a.root {
		if ok, err := a.ordinaryPath(a.brain, true); err != nil || !ok {
			if err != nil {
				out.Diagnostics = append(out.Diagnostics, fmt.Sprintf("Antigravity CLI brain 目录不可用：%v", err))
			}
			return out
		}
		if !enter(a.brain) {
			return out
		}
	}
	entries, err := a.readDir(a.brain)
	if err != nil {
		out.Diagnostics = append(out.Diagnostics, fmt.Sprintf("Antigravity CLI brain 目录不可读：%v", err))
		return out
	}
	for _, entry := range entries {
		conversation := filepath.Join(a.brain, entry.Name())
		path := filepath.Join(conversation, generatedDir, logsDir, transcriptName)
		if _, ok := a.sessionID(path); !ok {
			out.Diagnostics = append(out.Diagnostics, "Antigravity CLI 会话目录名不是有效 UTF-8，已跳过")
			continue
		}
		ok, err := a.checkedTranscript(path)
		if err != nil {
			out.Diagnostics = append(out.Diagnostics, fmt.Sprintf("Antigravity CLI 会话路径已跳过：%v", err))
			continue
		}
		if ok && enter(conversation) {
			out.Files = append(out.Files, path)
		}
	}
	sort.Strings(out.Files)
	return out
}

func (a *Adapter) ordinaryRootDir() (bool, error) {
	if a.acceptanceRoot != "" {
		return a.ordinaryPath(a.root, true)
	}
	info, err := os.Stat(a.root)
	return info != nil && info.IsDir(), err
}

func (a *Adapter) readTranscript(path string) (session string, raw []byte, pathKey string, err error) {
	if err = a.checkRoot(); err != nil {
		return
	}
	var ok bool
	session, ok = a.sessionID(path)
	if !ok {
		err = errSourceDenied
		return
	}
	ok, err = a.checkedTranscript(path)
	if err != nil {
		return
	}
	if !ok {
		err = errSourceDenied
		return
	}
	var f *os.File
	if a.acceptanceRoot != "" {
		f, err = discovery.OpenAcceptanceInput(path, a.acceptanceRoot)
	} else {
		f, err = openOrdinaryTranscript(path)
	}
	if err != nil {
		return
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	raw, err = io.ReadAll(f)
	if err != nil {
		return
	}
	pathKey, err = a.canonical(path)
	if err == nil {
		pathKey = strings.ToLower(pathKey)
	}
	return
}

func (a *Adapter) ParseFile(path string) (source.FileParse, error) {
	session, raw, key, err := a.readTranscript(path)
	if err != nil {
		return source.FileParse{Stats: source.CollectStats{IOErrors: 1}}, err
	}
	var project *string
	if p, ok := a.workspace.Project(session); ok {
		project = &p
	}
	out, _ := parseTranscript(raw, session, project, key, false)
	return out, nil
}

func (a *Adapter) ContentFingerprint(path string) (string, error) {
	_, raw, _, err := a.readTranscript(path)
	if err != nil {
		return "", err
	}
	return transcriptSHA256(raw), nil
}

type NativeCandidates struct {
	digest, sourceKey string
	steps             []uint64
}

func (c *NativeCandidates) Steps() []uint64 { return slices.Clone(c.steps) }
func (c *NativeCandidates) Digest() string  { return c.digest }

var antigravityCandidates struct {
	sync.Mutex
	index map[string][]uint64
}

func transcriptSHA256(raw []byte) string {
	sha := sha256.Sum256(raw)
	return hex.EncodeToString(sha[:])
}

func (a *Adapter) ScanNativeCandidates(path string) (*NativeCandidates, error) {
	if err := a.checkRoot(); err != nil {
		return nil, err
	}
	if !a.currentRootSelected() {
		return nil, errSourceDenied
	}
	session, raw, key, err := a.readTranscript(path)
	if err != nil {
		return nil, err
	}
	sum := transcriptSHA256(raw)
	antigravityCandidates.Lock()
	live, ok := antigravityCandidates.index[sum]
	antigravityCandidates.Unlock()
	if !ok {
		_, live = parseTranscript(raw, session, nil, "", true)
		if len(live) <= 4096 {
			antigravityCandidates.Lock()
			if len(antigravityCandidates.index) >= 256 || antigravityCandidates.index == nil {
				antigravityCandidates.index = make(map[string][]uint64)
			}
			antigravityCandidates.index[sum] = live
			antigravityCandidates.Unlock()
		}
	}
	return &NativeCandidates{digest: sum, sourceKey: key, steps: live}, nil
}

func (a *Adapter) NativeProjection(path string, selectedRoots []string, candidates *NativeCandidates, stats *sqliteengine.CaptureStats) NativeProjection {
	if candidates == nil || len(candidates.steps) == 0 {
		return emptyNativeProjection(NativeNoCandidates)
	}
	denied := func() NativeProjection { return emptyNativeProjection(NativeNoAuthorizedRoot) }
	if !slices.Contains(selectedRoots, a.root) || a.checkRoot() != nil || !a.currentRootSelected() {
		return denied()
	}
	session, ok := a.sessionID(path)
	profile := filepath.Dir(a.brain)
	if !ok || strings.ContainsAny(session, ":/\\") || !slices.Contains(selectedRoots, profile) {
		return denied()
	}
	if ok, err := a.checkedTranscript(path); err != nil || !ok {
		return denied()
	}
	if resolved, err := a.canonical(path); err != nil || strings.ToLower(resolved) != candidates.sourceKey {
		return denied()
	}
	if a.acceptanceRoot != "" {
		if resolved, err := a.canonical(profile); err != nil || resolved != profile {
			return denied()
		}
		if err := acceptance.RecordPath("source_root_read", profile, map[string]any{"agent": model.AntigravityCLI.String(), "projection": "native-step-model"}); err != nil {
			return denied()
		}
	}
	projected := loadNative(profile, session, candidates.steps, stats)
	projected.sourceKey, projected.transcriptDigest = candidates.sourceKey, candidates.digest
	return projected
}

// ApplyNativeProjection can only backfill the exact bytes and candidate steps
// this projection was requested for. It does not change tokens or checkpoints.
func ApplyNativeProjection(parsed *source.FileParse, candidates *NativeCandidates, projection NativeProjection) bool {
	if candidates == nil || parsed == nil || parsed.ContentSHA256 == nil ||
		*parsed.ContentSHA256 != candidates.digest || projection.State != NativeLoaded ||
		projection.sourceKey != candidates.sourceKey || projection.transcriptDigest != candidates.digest {
		return false
	}
	for i := range parsed.Events {
		event := &parsed.Events[i]
		if event.Model != model.UnknownModel || event.SourcePath != candidates.sourceKey {
			continue
		}
		step, err := strconv.ParseUint(event.RecordID, 10, 64)
		if err != nil {
			continue
		}
		if _, ok := slices.BinarySearch(candidates.steps, step); !ok {
			continue
		}
		if text, ok := projection.Model(step); ok {
			event.Model = text
		}
	}
	return true
}
