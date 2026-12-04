package tray

import (
	"errors"
	"slices"
	"testing"

	"github.com/egoist/mygo"
)

type fakeTray struct {
	menu          *mygo.Menu
	rect          mygo.Rectangle
	left, right   func()
	boundsCalls   int
	setMenus      int
	destroys      int
	unsubscribers int
}

func (f *fakeTray) Bounds() mygo.Rectangle {
	f.boundsCalls++
	return f.rect
}

func (f *fakeTray) SetMenu(menu *mygo.Menu) {
	f.setMenus++
	f.menu = menu
}

func (f *fakeTray) OnClick(fn func()) func() {
	f.left = fn
	return func() { f.unsubscribers++ }
}

func (f *fakeTray) OnRightClick(fn func()) func() {
	f.right = fn
	return func() { f.unsubscribers++ }
}

func (f *fakeTray) Destroy() {
	f.destroys++
}

type trayFixture struct {
	native        fakeTray
	tokens        mygo.TrayOptions
	change        func(string)
	probe         func()
	creates       int
	canceled      int
	removedLocale int
}

func (f *trayFixture) platform() platform {
	return platform{
		create: func(o mygo.TrayOptions) (nativeTray, error) {
			f.creates++
			f.tokens = o
			f.native.menu = o.Menu
			return &f.native, nil
		},
		locale: func() string { return "zh-Hans" },
		watchLocale: func(fn func(string)) func() {
			f.change = fn
			return func() { f.removedLocale++ }
		},
		schedule: func(fn func()) func() {
			f.probe = fn
			return func() { f.canceled++ }
		},
		checkBounds: true,
	}
}

func TestTrayRebuildsLabelsWithoutReplacingIcon(t *testing.T) {
	var f trayFixture
	var actions []string
	r, err := newTray(Options{
		Show:    func() { actions = append(actions, "show") },
		Refresh: func() { actions = append(actions, "refresh") },
		Quit:    func() { actions = append(actions, "quit") },
	}, f.platform())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	if f.tokens.ID != "main-tray" || f.tokens.ToolTip != "TokenScope" || len(f.tokens.Icon) < 8 {
		t.Fatalf("tray creation lacks stable identity or icon: %q, %q, icon bytes=%d", f.tokens.ID, f.tokens.ToolTip, len(f.tokens.Icon))
	}
	showMenu(t, f.native.menu, []string{"显示 TokenScope", "刷新", "退出 TokenScope"})
	f.change("en")
	showMenu(t, f.native.menu, []string{"Show TokenScope", "Refresh", "Quit TokenScope"})
	for _, id := range []string{"show", "refresh", "quit"} {
		item := f.native.menu.ItemByID(id)
		if item == nil || item.Click == nil {
			t.Fatalf("menu action %s lost on locale change", id)
		}
		item.Click(item, nil)
	}
	if !slices.Equal(actions, []string{"show", "refresh", "quit"}) || f.creates != 1 || f.native.setMenus != 1 {
		t.Fatalf("actions=%v native creates=%d menu replacements=%d", actions, f.creates, f.native.setMenus)
	}
	f.change("fr-FR")
	showMenu(t, f.native.menu, []string{"显示 TokenScope", "刷新", "退出 TokenScope"})
}

func TestTrayConfirmationIsDeferredAndNeedsPositiveBounds(t *testing.T) {
	var f trayFixture
	var reports []string
	r, err := newTray(Options{Diagnostic: func(state, _ string) { reports = append(reports, state) }}, f.platform())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.CanHide() || f.probe == nil || f.native.boundsCalls != 0 || len(reports) != 0 {
		t.Fatalf("construction trusted async success: hide=%v bounds calls=%d reports=%v", r.CanHide(), f.native.boundsCalls, reports)
	}
	f.native.rect = mygo.Rectangle{Width: 16, Height: 16}
	f.probe()
	if !r.CanHide() || f.native.boundsCalls != 1 || !slices.Equal(reports, []string{"verified"}) {
		t.Fatalf("positive bounds did not confirm tray: hide=%v calls=%d reports=%v", r.CanHide(), f.native.boundsCalls, reports)
	}
}

func TestTrayEmptyBoundsReportsUnverifiedAndClickCanRecover(t *testing.T) {
	var f trayFixture
	var reports, details []string
	var shows int
	r, err := newTray(Options{
		Show: func() { shows++ },
		Diagnostic: func(state, detail string) {
			reports, details = append(reports, state), append(details, detail)
		},
	}, f.platform())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	f.probe()
	if r.CanHide() || len(details) != 1 || details[0] == "" || !slices.Equal(reports, []string{"unverified"}) {
		t.Fatalf("empty bounds must diagnose without hiding: hide=%v reports=%v details=%v", r.CanHide(), reports, details)
	}
	f.native.right()
	if !r.CanHide() || shows != 0 || !slices.Equal(reports, []string{"unverified", "verified"}) {
		t.Fatalf("real right click should verify without showing window: hide=%v shows=%d reports=%v", r.CanHide(), shows, reports)
	}
	f.native.left()
	if shows != 1 || len(reports) != 2 {
		t.Fatalf("real left click should show window, not repeat diagnostics: shows=%d reports=%v", shows, reports)
	}
}

func TestTrayCloseCancelsAndSuppressesLateEvents(t *testing.T) {
	var f trayFixture
	var reports, shows int
	r, err := newTray(Options{
		Show:       func() { shows++ },
		Diagnostic: func(string, string) { reports++ },
	}, f.platform())
	if err != nil {
		t.Fatal(err)
	}
	oldShow := f.native.menu.ItemByID("show")
	r.Close()
	r.Close()
	f.probe()
	f.change("en")
	f.native.left()
	f.native.right()
	oldShow.Click(oldShow, nil)
	if r.CanHide() || reports != 0 || shows != 0 || f.native.setMenus != 0 || f.native.boundsCalls != 0 {
		t.Fatalf("late event reached closed tray: hide=%v diagnostics=%d shows=%d menu replacements=%d probes=%d",
			r.CanHide(), reports, shows, f.native.setMenus, f.native.boundsCalls)
	}
	if f.native.destroys != 1 || f.native.unsubscribers != 2 || f.removedLocale != 1 || f.canceled != 1 {
		t.Fatalf("close release counts: destroys=%d native listeners=%d locale listeners=%d pending timers=%d",
			f.native.destroys, f.native.unsubscribers, f.removedLocale, f.canceled)
	}
}

func TestTrayCreateErrorLeavesNoListenersOrProbe(t *testing.T) {
	var f trayFixture
	d := f.platform()
	refused := errors.New("synthetic tray creation refusal")
	d.create = func(mygo.TrayOptions) (nativeTray, error) { return nil, refused }
	r, err := newTray(Options{}, d)
	if r != nil || !errors.Is(err, refused) || f.probe != nil || f.change != nil {
		t.Fatalf("creation error created active tray: tray=%v err=%v", r, err)
	}
}

func showMenu(t *testing.T, menu *mygo.Menu, want []string) {
	t.Helper()
	var got []string
	for _, item := range menu.Items() {
		got = append(got, item.Label)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("tray menu labels=%q want %q", got, want)
	}
}
