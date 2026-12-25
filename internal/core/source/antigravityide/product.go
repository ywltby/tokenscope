package antigravityide

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/fsutil"
	"github.com/ywltby/tokenscope/internal/core/model"
)

const maxConversationFiles = 10000

// ConversationDirectory returns the direct conversation directory for a
// configured source root. A root that already names conversations is accepted
// so a manually configured path does not need to be guessed twice.
func ConversationDirectory(root string) string {
	root = filepath.Clean(root)
	if filepath.Base(root) == "conversations" {
		return root
	}
	return filepath.Join(root, "conversations")
}

// Discover returns only direct, valid .pb children of the conventional
// conversations directory. It never descends into other IDE data.
func Discover(root string) (files, diagnostics []string) {
	dir := ConversationDirectory(root)
	if dir == "" {
		return nil, nil
	}
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		diagnostics = append(diagnostics, "无法访问 "+model.AntigravityIDEName+" 会话目录")
		return nil, diagnostics
	}
	if ordinaryDir(dir) != nil {
		diagnostics = append(diagnostics, model.AntigravityIDEName+" 会话目录不是受保护的普通目录")
		return nil, diagnostics
	}
	d, err := os.Open(dir)
	if err != nil {
		diagnostics = append(diagnostics, "无法打开 "+model.AntigravityIDEName+" 会话目录")
		return nil, diagnostics
	}
	defer d.Close()
	entries, err := d.ReadDir(maxConversationFiles + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		diagnostics = append(diagnostics, "无法枚举 "+model.AntigravityIDEName+" 会话目录")
		return nil, diagnostics
	}
	if len(entries) > maxConversationFiles {
		diagnostics = append(diagnostics, model.AntigravityIDEName+" 会话文件超过读取上限，已跳过其余文件")
		entries = entries[:maxConversationFiles]
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".pb") || SessionName(entry.Name()) == "" || !entry.Type().IsRegular() {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		info, err := fsutil.InspectNoFollow(path)
		if err != nil || info.IsDir || info.Reparse || info.Links > 1 {
			continue
		}
		files = append(files, path)
	}
	return files, diagnostics
}

// ParseConversation decrypts one reader revision and returns the validated
// projection plus durable group evidence. Raw message bytes are not retained.
func ParseConversation(ctx context.Context, cascade string, raw []byte) (Header, []Response, []model.AntigravityIDEGroup, error) {
	pages, err := DirectPages(ctx, cascade, raw)
	if err != nil {
		return Header{}, nil, nil, err
	}
	rows, err := Read(ctx, cascade, pages)
	if err != nil {
		return Header{}, nil, nil, err
	}
	head, err := pages.Head(ctx)
	if err != nil {
		return Header{}, nil, nil, err
	}
	groups, err := groupEvidence(rows)
	if err != nil {
		return Header{}, nil, nil, err
	}
	return head, rows, groups, nil
}

func groupEvidence(rows []Response) ([]model.AntigravityIDEGroup, error) {
	type key struct {
		cascade, trajectory, kind string
		index                     int
	}
	byKey := make(map[key]*model.AntigravityIDEGroup)
	for _, row := range rows {
		k := key{row.Group.CascadeID, row.Group.TrajectoryID, row.Group.Kind, row.Group.Index}
		group := byKey[k]
		if group == nil {
			group = &model.AntigravityIDEGroup{
				CascadeID: k.cascade, TrajectoryID: k.trajectory, Kind: k.kind, Index: k.index, Detailed: row.Detailed,
			}
			byKey[k] = group
		} else if group.Detailed != row.Detailed {
			return nil, errConflict
		}
		group.ResponseIDs = append(group.ResponseIDs, row.ID)
	}
	groups := make([]model.AntigravityIDEGroup, 0, len(byKey))
	for _, group := range byKey {
		sort.Strings(group.ResponseIDs)
		group.ResponseIDs = compactStrings(group.ResponseIDs)
		if !group.Detailed && len(group.ResponseIDs) != 1 {
			return nil, errConflict
		}
		groups = append(groups, *group)
	}
	sort.Slice(groups, func(i, j int) bool {
		a, b := groups[i], groups[j]
		if a.CascadeID != b.CascadeID {
			return a.CascadeID < b.CascadeID
		}
		if a.TrajectoryID != b.TrajectoryID {
			return a.TrajectoryID < b.TrajectoryID
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return a.Index < b.Index
	})
	return groups, nil
}

func compactStrings(values []string) []string {
	out := values[:0]
	for _, value := range values {
		if len(out) == 0 || out[len(out)-1] != value {
			out = append(out, value)
		}
	}
	return out
}
