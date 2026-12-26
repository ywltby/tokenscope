package qoder

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/source/discovery"
)

// Keep the checked descriptor and its parent pinned until the final check.
// Neither a cache lookup nor parsing follows a link at the file or an ancestor.
type inputFile struct {
	file    *os.File
	parent  *os.Root
	release func()
	before  fs.FileInfo
}

func openInput(path string) (*inputFile, error) {
	parent, release, err := discovery.OpenScopedRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	name := filepath.Base(path)
	before, err := parent.Lstat(name)
	if err != nil {
		release()
		return nil, err
	}
	f, err := discovery.OpenScopedRegularFile(parent, name, before, path)
	if err != nil {
		release()
		return nil, err
	}
	if before.Size() < 0 || before.ModTime().UnixMilli() < 0 {
		_ = f.Close()
		release()
		return nil, fs.ErrInvalid
	}
	return &inputFile{file: f, parent: parent, release: release, before: before}, nil
}

func (f *inputFile) close() {
	_ = f.file.Close()
	f.release()
}

func (f *inputFile) stamp() string {
	t := f.before.ModTime()
	return fmt.Sprintf("%d:%d:%d", f.before.Size(), t.Unix(), t.Nanosecond())
}

func (f *inputFile) verify() error {
	after, err := f.parent.Lstat(f.before.Name())
	if err != nil {
		return err
	}
	if !after.Mode().IsRegular() || !os.SameFile(f.before, after) ||
		f.before.Size() != after.Size() || !f.before.ModTime().Equal(after.ModTime()) {
		return errors.New("采集期间 Qoder 会话文件发生变化")
	}
	return nil
}

type sessionInput struct {
	path       string
	state      *inputFile
	transcript *inputFile
}

func openSession(path, projectsRoot, acceptanceRoot string) (*sessionInput, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || filepath.Base(path) != "state.json" {
		return nil, fs.ErrInvalid
	}
	if acceptanceRoot != "" {
		rel, err := filepath.Rel(acceptanceRoot, projectsRoot)
		if err != nil || !filepath.IsLocal(rel) {
			return nil, fs.ErrInvalid
		}
	}
	rel, err := filepath.Rel(projectsRoot, path)
	if err != nil || !filepath.IsLocal(rel) || strings.Count(rel, string(filepath.Separator)) != 2 {
		return nil, fs.ErrInvalid
	}
	state, err := openInput(path)
	if err != nil {
		return nil, err
	}
	return &sessionInput{path: path, state: state}, nil
}

func (in *sessionInput) close() {
	if in.transcript != nil {
		in.transcript.close()
	}
	in.state.close()
}

func (in *sessionInput) openTranscript() (*os.File, error) {
	if in.transcript == nil {
		file, err := openInput(transcriptPath(in.path))
		if err != nil {
			return nil, err
		}
		in.transcript = file
	}
	return in.transcript.file, nil
}

func (in *sessionInput) fingerprint() string {
	fp := in.state.stamp()
	if in.transcript != nil {
		fp += "|" + in.transcript.stamp()
	}
	return fp
}

// A companion may arrive after state.json. Its presence then changes the
// request count and model even if the workspace came from the state.
func (in *sessionInput) matches(cached string) bool {
	state, transcript, used := strings.Cut(cached, "|")
	if state != in.state.stamp() {
		return false
	}
	_, err := in.openTranscript()
	if !used {
		return errors.Is(err, fs.ErrNotExist)
	}
	return err == nil && transcript == in.transcript.stamp()
}

func (in *sessionInput) verify() error {
	if in.transcript != nil {
		if err := in.transcript.verify(); err != nil {
			return err
		}
	}
	return in.state.verify()
}
