package components

import (
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/format"
	"github.com/ywltby/tokenscope/internal/ui/theme"
)

type CostScope uint8

const (
	CostRow CostScope = iota
	CostRange
	CostTableTotal
)

type CostPart struct {
	Label string
	// Amount is decimal USD text supplied by the backend.
	Amount string
}

// CostFormula carries the backend values for a single priced token bucket.
type CostFormula struct {
	Label, Tokens, UnitPrice, Subtotal string
}

type CostPopoverOptions struct {
	Scope    CostScope
	Locale   string
	Amount   string
	Partial  bool
	Parts    []CostPart
	Formulas []CostFormula
	Details  []string
	FontSize float32
}

type costPopoverState struct {
	open, pinned           bool
	blockHover, blockFocus bool
	scroll                 ui.ScrollState
	lastPosition           float32
	lastScroll             time.Time
}

func (s *costPopoverState) dismiss(hovered, focused bool) {
	s.open, s.pinned = false, false
	s.blockHover, s.blockFocus = hovered, focused
	s.scroll.Y, s.lastPosition = 0, 0
	s.lastScroll = time.Time{}
}

// CostPopover renders the amount as one native button and shows the cost
// breakdown in a single panel. Use c.Key with the row's identity when
// rows can reorder.
func CostPopover(c *ui.Context, p theme.Tokens, o CostPopoverOptions) ui.Element {
	amount := format.Money(o.Amount, format.Summary, o.Locale)
	unknown := amount[0] != '$' && amount[0] != '-'
	ink := p.Text
	if unknown || (o.Scope == CostRow && o.Partial) {
		ink = p.Warning
	}
	size := o.FontSize
	if size <= 0 {
		size = 13
	}
	anchor := ui.ButtonBase(c).Role(ui.RoleButton).Label(amount).Cursor(ui.CursorPointer).
		Radius(4).FocusRing(true).FocusRingColor(p.Accent).FocusRingOffset(2)
	// A selectable table amount needs keyboard focus for Copy. The range
	// button keeps its existing focus behavior.
	if o.Scope == CostRange {
		anchor.KeepFocus()
	}
	var labelClick bool
	anchor.Children(func() {
		label := ui.Text(c, amount).FontSize(size).TextColor(ink).FontFeatures("tnum")
		if o.Scope != CostRange {
			labelClick = SelectableNumberClicked(label)
		}
	})

	s := ui.Local(anchor, costPopoverState{}, func() costPopoverState { return costPopoverState{} })
	hovered, focused := anchor.Hovered(), anchor.Focused()
	s.blockHover = s.blockHover && hovered
	s.blockFocus = s.blockFocus && focused
	if anchor.Clicked() || labelClick {
		if s.pinned {
			s.dismiss(hovered, focused)
			return anchor
		}
		s.pinned = true
	}
	showFromAnchor := hovered && !s.blockHover || focused && !s.blockFocus || s.pinned
	if !showFromAnchor && !s.open {
		return anchor
	}
	if !s.open {
		// The first layout reports whether the body needs a Tab stop.
		c.AnimationFrame()
	}
	if s.scroll.Y != s.lastPosition {
		s.lastPosition = s.scroll.Y
		s.lastScroll = c.Now()
	}
	open := true
	title, unit := costPopoverLabels(o.Scope, o.Locale)
	width, height := c.Size()
	width = min(480, max(0, width-16))
	var total ui.Element
	panel := ui.PopoverBase(c, anchor, &open, func(panel ui.Element) {
		panel.Label(title).Width(width).Radius(12).Border(1, p.PopoverStroke).
			Shadow(0, 12, 48, 0, p.CardShadow).Material(theme.GlassSurface(p.SurfaceElevated, 16)).
			MaxHeight(height * .6)
		scroll := ui.Scroll(c).Padding(12).TrackScroll(&s.scroll).
			KeepScrollbars(true).Scrollbars(scrollbarActive(c, s.lastScroll))
		if s.scroll.MaxY > 0 {
			scroll.Focusable().Label(title).FocusRing(true).FocusRingColor(p.Accent)
		}
		scroll.Children(func() {
			ui.Column(c).Gap(8).Children(func() {
				contentWidth := width - 26
				total = costAmountRow(c, p, title, o.Amount, o.Locale, 600, contentWidth)
				for _, part := range o.Parts {
					costAmountRow(c, p, part.Label, part.Amount, o.Locale, 400, contentWidth)
				}
				if len(o.Formulas) != 0 {
					ui.Column(c).Background(p.SurfaceSolid).Radius(8).Padding(8).Gap(4).Children(func() {
						ui.Text(c, unit).FontSize(12).TextColor(p.TextSecondary)
						for _, formula := range o.Formulas {
							text := formula.Label + " · " + format.GroupDecimalInteger(formula.Tokens) + " × " +
								format.Money(formula.UnitPrice, format.Unit, o.Locale) + " / M " +
								format.Money(formula.Subtotal, format.FormulaResult, o.Locale)
							ui.Text(c, text).FontSize(12).TextColor(p.Text).FontFeatures("tnum")
						}
					})
				}
				for _, detail := range o.Details {
					ui.Text(c, detail).FontSize(12).TextColor(p.TextSecondary)
				}
			})
		})
	})
	panelFocused := panel.FocusWithin()
	if !open || !showFromAnchor && !panel.Hovered() && !panelFocused {
		if panelFocused {
			anchor.Focus(ui.FocusOptions{PreventScroll: true})
		}
		s.dismiss(hovered, focused || panelFocused)
		c.Invalidate()
		return anchor
	}
	s.open = true
	return anchor.Expanded(true).DescribedBy(panel).DescribedBy(total)
}

func costAmountRow(c *ui.Context, p theme.Tokens, label, amount, locale string, weight int, width float32) ui.Element {
	formatted := format.Money(amount, format.Popover, locale)
	labelWidth, _ := c.MeasureText(0, ui.Span{Text: label, Size: 13, Weight: weight})
	amountWidth, _ := c.MeasureText(0, ui.Span{Text: formatted, Size: 13, Weight: weight, Features: "tnum"})
	inline := labelWidth+amountWidth+12 <= width
	var row ui.Element
	if inline {
		row = ui.Row(c).Gap(12).AlignItems(ui.Center)
	} else {
		row = ui.Column(c).Gap(4)
	}
	var value ui.Element
	row.FillWidth().Children(func() {
		heading := ui.Text(c, label).FontSize(13).FontWeight(weight).TextColor(p.Text)
		value = ui.Text(c, formatted).
			FontSize(13).FontWeight(weight).TextColor(p.Text).FontFeatures("tnum").TextAlign(ui.End)
		if inline {
			heading.Grow(1)
		} else {
			value.FillWidth()
		}
	})
	return value
}

func costPopoverLabels(scope CostScope, locale string) (title, unit string) {
	if locale == "en" || locale == "en-US" {
		title = "Row cost"
		if scope == CostRange {
			title = "Current scope"
		}
		return title, "Unit price in USD / 1M token"
	}
	title = "本行费用"
	if scope == CostRange {
		title = "当前范围费用"
	}
	return title, "单价量纲：USD / 1M token（每百万 token）"
}
