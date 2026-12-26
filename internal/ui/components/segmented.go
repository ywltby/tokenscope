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
	Icon       func(*ui.Context, ui.Color)
	IconSuffix string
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

const (
	SegmentedHitSize = 32
	segmentBorder    = 1
	segmentPadding   = 2
	selectionInset   = 1
	SegmentedHeight  = SegmentedHitSize + 2*(segmentBorder+segmentPadding)
)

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
		var itemWidth float32 = SegmentedHitSize
		if item.Icon == nil {
			regular, _ := c.MeasureText(0, ui.Span{Text: item.Label, Size: 13, Weight: 400})
			selected, _ := c.MeasureText(0, ui.Span{Text: item.Label, Size: 13, Weight: 600})
			itemWidth = max(itemWidth, float32(math.Ceil(float64(max(regular, selected))))+16)
		}
		if item.Icon != nil && item.IconSuffix != "" {
			suffix, _ := c.MeasureText(0, ui.Span{Text: item.IconSuffix, Size: 12, Weight: 600})
			itemWidth += float32(math.Ceil(float64(suffix))) + 4
		}
		rects[i] = segmentRect{offset: width, width: itemWidth}
		width += itemWidth
	}

	track := parts.Track.Label(options.Label).Height(SegmentedHeight).
		Width(width+2*(segmentBorder+segmentPadding)).Padding(segmentPadding).
		AlignItems(ui.Center).Radius(8).Background(p.Fill).Border(segmentBorder, p.ControlStroke)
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
		// MyGo v0.11.1 resolves Absolute against the padding box (inside
		// the border). Leave one more pixel inside each full-size radio.
		const inset = segmentPadding + selectionInset
		highlight := ui.Box(c).Absolute().Top(inset).
			Size(highlightWidth-2*selectionInset, SegmentedHitSize-2*selectionInset).Radius(6).
			Background(p.AccentSoft).Border(1, p.Accent).Shadow(0, 0, 2, 0, p.SelectedGlow).
			PassThrough().AccessHidden(true)
		if c.Direction() == ui.RightToLeft {
			highlight.Right(inset + offset)
		} else {
			highlight.Left(inset + offset)
		}
		for i, item := range options.Items {
			button := parts.Segment(i).Label(item.Label).Size(rects[i].width, SegmentedHitSize).Radius(6).
				FocusRingColor(p.Accent).FocusRingOffset(-4)
			if button.FocusVisible() {
				button.ZIndex(1).InsetShadow(0, 0, 3, 0, p.FocusHalo)
			}
			color, weight := p.TextSecondary, 400
			if i == selected {
				color, weight = p.Text, 600
			}
			button.Children(func() {
				if item.Icon == nil {
					ui.Text(c, item.Label).FontSize(13).FontWeight(weight).TextColor(color).SingleLine()
				} else if item.IconSuffix != "" {
					ui.Row(c).AlignItems(ui.Center).Gap(4).Children(func() {
						item.Icon(c, color)
						ui.Text(c, item.IconSuffix).FontSize(12).FontWeight(600).TextColor(color).SingleLine().AccessHidden(true)
					})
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
