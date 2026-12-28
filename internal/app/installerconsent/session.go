// Package installerconsent holds one installer's decision in memory. It does
// not initialize the desktop, import history or create a pending consent file.
package installerconsent

import (
	"errors"
	"io/fs"
	"path/filepath"

	"github.com/ywltby/tokenscope/internal/core/fsutil"
	"github.com/ywltby/tokenscope/internal/core/settings"
)

var ErrDeclined = errors.New("installation declined")

type Session struct {
	path     string
	reviewed settings.ConsentCheck
}

// Validate the fixed per-user destinations again after waiting for the
// wizard. Never follow redirected settings or replace multiply linked files.
func checkPath(path string, legacy bool) error {
	dir := filepath.Dir(path)
	files := []string{dir, path}
	if legacy {
		files = append(files, filepath.Join(dir, "settings.json"))
	}
	for _, p := range files {
		info, err := fsutil.InspectNoFollow(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if info.Reparse || info.IsDir != (p == dir) || (!info.IsDir && info.Links > 1) {
			return errors.New("unsafe settings path")
		}
	}
	return nil
}

func Review(path string, ask func() bool) (*Session, error) {
	if err := checkPath(path, false); err != nil {
		return nil, err
	}
	check, err := settings.PeekConsent(path)
	if err != nil {
		return nil, err
	}
	if check.State != settings.ConsentGranted && !ask() {
		return nil, ErrDeclined
	}
	return &Session{path: path, reviewed: check}, nil
}

// Cancel and Commit run serially on the installer connection.
func (s *Session) Cancel() { *s = Session{} }

func (s *Session) Commit() error {
	if s.path == "" {
		return settings.ErrConsentChanged
	}
	if err := checkPath(s.path, s.reviewed.State == settings.ConsentMissing); err != nil {
		return err
	}
	var err error
	if s.reviewed.State == settings.ConsentGranted {
		// A previously granted check is never permission to write.
		_, err = settings.LoadConsented(s.path)
	} else {
		err = settings.CommitConsent(s.path, s.reviewed)
	}
	if err == nil || errors.Is(err, settings.ErrConsentChanged) {
		s.Cancel()
	}
	return err
}
