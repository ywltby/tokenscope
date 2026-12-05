package components

import (
	"math"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/ui/theme"
)

type Segment struct {
	Label string
	// Icon replaces the visible label. The label remains available to
	// assistive technology and as a pointer tooltip.
	Icon func(*ui.Context, ui.Color)
}

type SegmentedOptions struct {
	Label    string
	Selected *int
	Items    []Segment
	OnChange func(int)
}

type segmentRect struct {
	offset, width float32
}

type segmentSelection struct {
	index int
	rect  segmentRect
}

var segmentSlide = ui.Animation{
	Duration: 200 * time.Millisecond,
	Ease:     ui.CubicBezier(.25, .1, .25, 1),
}

// Segmented binds one native radio group to the selected index.
func Segmented(c *ui.Context, p theme.Tokens, options SegmentedOptions) ui.Element {
	if len(options.Items) == 0 || options.Selected == nil {
		return ui.Element{}
	}
	parts := ui.SegmentedBase(c, options.Selected, len(options.Items))
	rects := make([]segmentRect, len(options.Items))
	var width float32
	for i, item := range options.Items {
		var itemWidth float32 = 32
		if item.Icon == nil {
			regular, _ := c.MeasureText(0, ui.Span{Text: item.Label, Size: 13, Weight: 400})
			selected, _ := c.MeasureText(0, ui.Span{Text: item.Label, Size: 13, Weight: 600})
			itemWidth = max(itemWidth, float32(math.Ceil(float64(max(regular, selected))))+16)
		}
		rects[i] = segmentRect{offset: width, width: itemWidth}
		width += itemWidth
	}

	track := parts.Track.Label(options.Label).Height(32).Width(width+4).Padding(1).
		AlignItems(ui.Center).Radius(8).Background(p.Fill).Border(1, p.ControlStroke)
	selected := *options.Selected
	target := rects[selected]
	previous := ui.Local(track, "selection", func() segmentSelection {
		return segmentSelection{index: selected, rect: target}
	})
	if c.Preferences().ReduceMotion || previous.index >= len(rects) || previous.rect != rects[previous.index] {
		track.Jump("offset", target.offset)
		track.Jump("width", target.width)
	}
	offset := track.AnimateTo("offset", target.offset, segmentSlide)
	highlightWidth := track.AnimateTo("width", target.width, segmentSlide)
	*previous = segmentSelection{index: selected, rect: target}

	track.Children(func() {
		// Paint the only selection layer under the radio buttons. Both this
		// layer and the buttons use the same measured widths on every frame.
		highlight := ui.Box(c).Absolute().Top(1).Size(highlightWidth, 28).Radius(6).
			Background(p.AccentSoft).Border(1, p.Accent).Shadow(0, 0, 6, 2, p.SelectedGlow).
			PassThrough().AccessHidden(true)
		if c.Direction() == ui.RightToLeft {
			highlight.Right(1 + offset)
		} else {
			highlight.Left(1 + offset)
		}
		for i, item := range options.Items {
			button := parts.Segment(i).Label(item.Label).Size(rects[i].width, 28).Radius(6).
				FocusRingColor(p.Accent).FocusRingOffset(2)
			if button.FocusVisible() {
				button.ZIndex(1).Shadow(0, 0, 0, 6, p.FocusHalo)
			}
			color, weight := p.TextSecondary, 400
			if i == selected {
				color, weight = p.Text, 600
			}
			button.Children(func() {
				if item.Icon == nil {
					ui.Text(c, item.Label).FontSize(13).FontWeight(weight).TextColor(color).SingleLine()
				} else {
					item.Icon(c, color)
				}
			})
			if item.Icon != nil {
				button.Tooltip(item.Label)
			}
		}
	})
	if track.Changed() && options.OnChange != nil {
		options.OnChange(*options.Selected)
	}
	return track
}
