package charts

import (
	"math"
	"strings"
	"unicode"

	"github.com/egoist/mygo/ui"
)

const (
	axisFontSize  = 12
	canvasLeft    = 12
	canvasRight   = 64
	canvasTop     = 16
	canvasBottom  = 64
	labelGap      = 8
	labelSafety   = 4
	minPlotWidth  = 220
	maxLabelWidth = 260
	categoryPitch = 24
)

func categoryHeight(n int) float32 {
	return float32(max(320, n*categoryPitch+canvasTop+canvasBottom))
}

func labelBudget(width float32) float32 {
	available := width - canvasLeft - canvasRight - labelGap - labelSafety - minPlotWidth
	return max(0, min(maxLabelWidth, width*.28, available))
}

type labelMeasure struct {
	font, locale string
	scale        float32
	widths       map[string]float32
}

func (m *labelMeasure) use(c *ui.Context) bool {
	font, locale, scale := c.Theme().Font, c.Locale(), c.Preferences().TextScale
	if m.widths != nil && m.font == font && m.locale == locale && m.scale == scale {
		return false
	}
	m.font, m.locale, m.scale = font, locale, scale
	m.widths = make(map[string]float32)
	return true
}

func (m *labelMeasure) width(c *ui.Context, text string) float32 {
	if w, ok := m.widths[text]; ok {
		return w
	}
	w, _ := c.MeasureText(0, ui.Span{Text: text, Size: axisFontSize})
	if len(m.widths) < 4096 {
		m.widths[text] = w
	}
	return w
}

func (m *labelMeasure) endEllipsis(c *ui.Context, text string, budget float32) (string, float32) {
	if w := m.width(c, text); w <= budget {
		return text, w
	}
	const ellipsis = "…"
	if ellipsisWidth := m.width(c, ellipsis); ellipsisWidth >= budget {
		return ellipsis, ellipsisWidth
	}
	chars := []rune(text)
	lo, hi := 1, len(chars)-1
	best, width := ellipsis, m.width(c, ellipsis)
	for lo <= hi {
		mid := lo + (hi-lo)/2
		candidate := strings.TrimRightFunc(string(chars[:mid]), unicode.IsSpace) + ellipsis
		if measured := m.width(c, candidate); measured <= budget {
			best, width = candidate, measured
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	return best, width
}

func axisWidth(maxTextWidth float32) float32 {
	return float32(math.Ceil(float64(maxTextWidth))) + labelSafety + labelGap
}
