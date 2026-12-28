// The setup-only helper lives in NSIS's private plug-in directory. It never
// accepts a settings path, a revision or a consent decision as input.
package main

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/installerconsent"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/ui/dialogs"
	"github.com/ywltby/tokenscope/internal/ui/theme"
	"github.com/ywltby/tokenscope/locales"
	"golang.org/x/sys/windows"
)

func main() { os.Exit(run(os.Args[1:])) }

// Duplicate unnamed handles from the actual parent only. No persistent
// identifier, second-instance forwarding or global consent event is involved.
func connect(args []string) (parent windows.Handle, signals [4]windows.Handle, err error) {
	if len(args) != 4 {
		return 0, signals, windows.ERROR_INVALID_PARAMETER
	}
	parent, err = windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_DUP_HANDLE, false, uint32(os.Getppid()))
	if err != nil {
		return
	}
	for i, value := range args {
		var h uint64
		h, err = strconv.ParseUint(value, 10, 32)
		if err == nil && h == 0 {
			err = windows.ERROR_INVALID_HANDLE
		}
		if err == nil {
			access := uint32(windows.EVENT_MODIFY_STATE)
			if i == 1 || i == 2 {
				access = windows.SYNCHRONIZE
			}
			err = windows.DuplicateHandle(parent, windows.Handle(h), windows.CurrentProcess(), &signals[i], access, false, 0)
		}
		if err != nil {
			break
		}
	}
	return
}

func run(args []string) int {
	if len(args) != 5 {
		return 2
	}
	parent, signals, err := connect(args[1:])
	if parent != 0 {
		defer windows.CloseHandle(parent)
	}
	for _, h := range signals {
		if h != 0 {
			defer windows.CloseHandle(h)
		}
	}
	if err != nil {
		return 2
	}
	ready, commit, cancel, failed := signals[0], signals[1], signals[2], signals[3]
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return 2
	}
	path := filepath.Join(home, ".tokenscope", "settings.toml")
	var uiErr error
	session, err := installerconsent.Review(path, func() bool {
		lang := "en"
		if args[0] == "2052" {
			lang = "zh-Hans"
		}
		var accepted bool
		accepted, uiErr = prompt(lang, parent, cancel)
		return accepted && uiErr == nil
	})
	if uiErr != nil {
		return 2
	}
	if errors.Is(err, installerconsent.ErrDeclined) {
		return 1
	}
	if err != nil {
		return 2
	}
	defer session.Cancel()
	waits := []windows.Handle{parent, cancel, commit}
	// A premature signal cannot stand in for a later successful install.
	if n, e := windows.WaitForMultipleObjects(waits, false, 0); e != nil || n != uint32(windows.WAIT_TIMEOUT) {
		return 2
	}
	if windows.SetEvent(ready) != nil {
		return 2
	}
	for {
		n, e := windows.WaitForMultipleObjects(waits, false, windows.INFINITE)
		if e != nil || n != windows.WAIT_OBJECT_0+2 {
			return 1
		}
		err = session.Commit()
		if err == nil {
			if windows.SetEvent(ready) != nil {
				return 3
			}
			return 0
		}
		if errors.Is(err, settings.ErrConsentChanged) || windows.SetEvent(failed) != nil {
			return 3
		}
		// Retry only on another explicit request from this same wizard.
	}
}

func prompt(lang string, parent, cancel windows.Handle) (bool, error) {
	exe, err := os.Executable()
	if err != nil {
		return false, err
	}
	mygo.App.SetName("TokenScope Setup")
	mygo.App.SetPath(mygo.PathLogs, exe)
	mygo.App.SetPath(mygo.PathUserData, filepath.Dir(exe))
	mygo.App.SetPath(mygo.PathCache, filepath.Dir(exe))
	if err := os.Setenv("MYGO_LOCALE", lang); err != nil {
		return false, err
	}
	m := locales.In(lang)
	accepted := false
	doc := 0
	mygo.App.WhenReady(func() {
		dark := mygo.Theme.IsDark()
		opts := mygo.WindowOptions{Title: m.InstallerTitle(), Width: 730, Height: 620, MinWidth: 600, MinHeight: 500, UseContentSize: true}
		opts.Content = ui.View(func(c *ui.Context) {
			theme.Apply(c, dark)
			p := theme.Palette(dark)
			theme.Ambient(c, p, func() {
				ui.Column(c).Fill().AlignItems(ui.Center).Justify(ui.Center).Children(func() {
					dialogs.InstallerConsent(c, p, m, lang, &doc, func() { accepted = true; mygo.App.Quit() }, mygo.App.Quit)
				})
			})
		})
		mygo.NewWindow(opts)
	})
	// Do not leave a modal window behind if setup exits during review.
	done, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return false, err
	}
	defer windows.CloseHandle(done)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		n, e := windows.WaitForMultipleObjects([]windows.Handle{done, parent, cancel}, false, windows.INFINITE)
		if e != nil || n != windows.WAIT_OBJECT_0 {
			mygo.App.Quit()
		}
	}()
	err = mygo.App.Run()
	windows.SetEvent(done)
	<-stopped
	return accepted, err
}
