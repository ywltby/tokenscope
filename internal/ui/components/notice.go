package components

import (
	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/ui/theme"
)

type NoticeSeverity uint8

const (
	NoticeInfo NoticeSeverity = iota
	NoticeWarning
	NoticeError
)

type NoticeAction struct {
	Label    string
	Disabled bool
	Run      func()
}

type Notice struct {
	Text     string
	Severity NoticeSeverity
	Actions  []NoticeAction
}

type NoticeLabels struct {
	Expand, Collapse string
	Count            func(int) string
}

type NoticeOptions struct {
	Inline bool
	Items  []Notice
	Labels NoticeLabels
}

func NoticeBar(c *ui.Context, p theme.Tokens, options NoticeOptions) ui.Element {
	if len(options.Items) == 0 {
		return ui.Element{}
	}
	highest := options.Items[0]
	for _, item := range options.Items[1:] {
		if item.Severity > highest.Severity {
			highest = item
		}
	}
	headline := highest.Text
	multiple := len(options.Items) > 1
	if multiple && options.Labels.Count != nil {
		headline += options.Labels.Count(len(options.Items))
	}
	role := ui.RoleStatus
	if highest.Severity == NoticeError {
		role = ui.RoleAlert
	}

	bar := ui.Column(c).FillWidth().Radius(12).Padding(8, 12).Gap(4).Role(role).Label(headline)
	if options.Inline {
		bar.Background(p.Fill)
	} else {
		bar.Material(theme.GlassSurface(p.Surface, 20)).Border(1, p.GlassStroke).
			InsetShadow(0, 1, 0, 0, p.GlassHighlight).Shadow(0, 8, 32, 0, p.CardShadow)
	}
	open := ui.Local(bar, "expanded", func() bool { return false })
	bar.Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
			noticeIcon(c, p, highest.Severity)
			ui.Text(c, headline).Grow(1).TextColor(p.Text).FontSize(14)
			if multiple {
				label := options.Labels.Expand
				if *open {
					label = options.Labels.Collapse
				}
				Button(c, p, ButtonOptions{
					Label: label, Kind: Text, OnClick: func() { *open = !*open },
				}).Expanded(*open)
			}
			if !multiple || !*open {
				noticeActions(c, p, highest.Actions)
			}
		})
		if multiple && *open {
			for _, item := range options.Items {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
					noticeIcon(c, p, item.Severity)
					ui.Text(c, item.Text).Grow(1).TextColor(p.Text).FontSize(14)
					noticeActions(c, p, item.Actions)
				})
			}
		}
	})
	return bar
}

func noticeActions(c *ui.Context, p theme.Tokens, actions []NoticeAction) {
	for _, action := range actions {
		Button(c, p, ButtonOptions{Label: action.Label, Kind: Text, Disabled: action.Disabled, OnClick: action.Run})
	}
}

func noticeIcon(c *ui.Context, p theme.Tokens, severity NoticeSeverity) {
	ui.Box(c).Size(16, 16).Shrink(0).AccessHidden(true).Draw(func(painter *ui.Painter, r ui.Rect) {
		x, y := r.X, r.Y
		path := new(ui.Path)
		switch severity {
		case NoticeError:
			path.Circle(x+8, y+8, 6)
			path.MoveTo(x+6, y+6).LineTo(x+10, y+10)
			path.MoveTo(x+10, y+6).LineTo(x+6, y+10)
			painter.StrokePath(path, 1.5, p.Error)
		case NoticeWarning:
			path.MoveTo(x+8, y+2).LineTo(x+14, y+13).LineTo(x+2, y+13).Close()
			path.MoveTo(x+8, y+6).LineTo(x+8, y+9)
			painter.StrokePath(path, 1.5, p.Warning)
			painter.Fill(ui.Rect{X: x + 7.25, Y: y + 10.5, W: 1.5, H: 1.5}, p.Warning, .75)
		default:
			path.Circle(x+8, y+8, 6)
			path.MoveTo(x+8, y+7).LineTo(x+8, y+11)
			painter.StrokePath(path, 1.5, p.Info)
			painter.Fill(ui.Rect{X: x + 7.25, Y: y + 4.5, W: 1.5, H: 1.5}, p.Info, .75)
		}
	})
}
