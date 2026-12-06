// Package tray owns TokenScope's native notification-area icon.
package tray

import (
	_ "embed"
	"runtime"
	"time"

	"github.com/egoist/mygo"
	"github.com/ywltby/tokenscope/locales"
)

//go:embed icon.png
var iconPNG []byte

const confirmationDelay = 250 * time.Millisecond

type Options struct {
	Show, Quit, Refresh func()
	// Diagnostic reports the Windows registration observation. An empty
	// detail accompanies positive evidence, and an unverified result is
	// actionable because the shell must minimize to the taskbar instead.
	Diagnostic func(state, detail string)
}

// Tray and its callbacks are owned by the native UI thread.
type Tray struct {
	native    nativeTray
	opts      Options
	verified  bool
	detach    []func()
	stopProbe func()
}

type nativeTray interface {
	Bounds() mygo.Rectangle
	SetMenu(*mygo.Menu)
	OnClick(func()) func()
	OnRightClick(func()) func()
	Destroy()
}

type platform struct {
	create      func(mygo.TrayOptions) (nativeTray, error)
	locale      func() string
	watchLocale func(func(string)) func()
	schedule    func(func()) func()
	checkBounds bool
}

// New creates the tray on the UI thread after MyGo is ready. Only its menu
// changes on locale changes, never the icon or its native identity.
func New(o Options) (*Tray, error) {
	return newTray(o, platform{
		create:      func(opts mygo.TrayOptions) (nativeTray, error) { return mygo.NewTray(opts) },
		locale:      mygo.App.Locale,
		watchLocale: mygo.App.OnLocaleChanged,
		schedule: func(fn func()) func() {
			timer := time.AfterFunc(confirmationDelay, func() { mygo.RunOnMain(fn) })
			return func() { timer.Stop() }
		},
		checkBounds: runtime.GOOS == "windows",
	})
}

func newTray(o Options, d platform) (*Tray, error) {
	t := &Tray{opts: o}
	native, err := d.create(mygo.TrayOptions{
		ID: "main-tray", Icon: iconPNG, ToolTip: "TokenScope", Menu: t.menu(d.locale()),
	})
	if err != nil {
		return nil, err
	}
	t.native = native
	t.detach = []func(){
		native.OnClick(func() {
			if t.native == nil {
				return
			}
			t.confirm()
			if t.native != nil && t.opts.Show != nil {
				t.opts.Show()
			}
		}),
		native.OnRightClick(t.confirm),
		d.watchLocale(func(tag string) {
			if t.native != nil {
				t.native.SetMenu(t.menu(tag))
			}
		}),
	}
	if d.checkBounds {
		t.stopProbe = d.schedule(t.probe)
	} else {
		// Other desktop backends do not have the Windows async registration
		// ambiguity, and Linux does not expose screen bounds for tray icons.
		t.verified = true
	}
	return t, nil
}

func (t *Tray) menu(tag string) *mygo.Menu {
	label := locales.In(tag)
	item := func(id, title string, action func()) *mygo.MenuItem {
		return &mygo.MenuItem{ID: id, Label: title, Disabled: action == nil,
			Click: func(*mygo.MenuItem, *mygo.Window) {
				if t.native != nil && action != nil {
					action()
				}
			},
		}
	}
	items := []*mygo.MenuItem{item("show", label.TrayShow(), t.opts.Show)}
	if t.opts.Refresh != nil {
		items = append(items, item("refresh", label.Refresh(), t.opts.Refresh))
	}
	items = append(items, item("quit", label.TrayQuit(), t.opts.Quit))
	return mygo.NewMenu(items)
}

func (t *Tray) probe() {
	t.stopProbe = nil
	if t.native == nil || t.verified {
		return
	}
	// MyGo v0.11.1 returns before Windows registers the icon (#2123).
	// Positive bounds are evidence, but empty bounds can also mean an
	// overflow icon. Do not destroy or mislabel an unverified icon.
	bounds := t.native.Bounds()
	if bounds.Width > 0 && bounds.Height > 0 {
		t.confirm()
	} else if t.opts.Diagnostic != nil {
		t.opts.Diagnostic("unverified", "Windows 未报告托盘图标位置，图标可能尚未注册或处于折叠菜单。关闭窗口时先最小化到任务栏。")
	}
}

func (t *Tray) confirm() {
	if t.native == nil || t.verified {
		return
	}
	t.verified = true
	t.cancelProbe()
	if t.opts.Diagnostic != nil {
		t.opts.Diagnostic("verified", "")
	}
}

func (t *Tray) cancelProbe() {
	if stop := t.stopProbe; stop != nil {
		t.stopProbe = nil
		stop()
	}
}

// CanHide reports whether the shell has proof that its window can be
// restored from the tray. Until then it should use the native taskbar.
func (t *Tray) CanHide() bool {
	return t.native != nil && t.verified
}

// Close removes the icon and its callbacks. Queued native events are ignored.
func (t *Tray) Close() {
	if native := t.native; native != nil {
		t.native = nil
		t.cancelProbe()
		for _, off := range t.detach {
			off()
		}
		t.detach = nil
		native.Destroy()
	}
}
