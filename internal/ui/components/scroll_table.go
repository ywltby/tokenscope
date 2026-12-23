package components

import (
	"math"
	"slices"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/ui/theme"
)

const (
	tableBatch     = 200
	tableNearEnd   = 160
	tableMaxHeight = 420
	scrollbarIdle  = 800 * time.Millisecond
	tableCellSize  = 13
)

// ScrollTableState retains the current batch and its scroll anchor
// across renders. Give each table its own state.
type ScrollTableState struct {
	list                   ui.ListState
	position               ui.ScrollState
	key, revision          string
	limit, shown, lastRows int
	holdShown, holdPasses  int
	holdAt                 time.Time
	requested, engaged     bool
	lastPosition           float32
	lastScroll             time.Time
	windowWidth            float32
	textWidths             map[string]float32
	font, locale           string
	textScale              float32
	columnTitles           []string
	columnSizes            []float32
	columnRev              string
	columnRows             int
}

type ScrollTableOptions struct {
	// Key changes when a new filter or dataset should restart at the top.
	Key, Label, Status string
	// Revision identifies the current snapshot while preserving its scroll
	// anchor. Supply a new value when replacing the data or its text.
	Revision                              string
	Columns                               []string
	Rows                                  int
	MaxHeight                             float32
	Dark, ShowChevron                     bool
	RemoteMore, RemoteBusy, RemoteBlocked bool
	// OnLoadMore reports whether a request actually started.
	OnLoadMore func() bool
	// RowKey names a stable row across refreshes and reordering.
	RowKey, RowLabel func(int) string
	OnSelect         func(int)
	// OnSort enables sortable headers. The caller supplies the ordered rows.
	OnSort         func(column int)
	SortColumn     int
	SortDescending bool
	// CellText supplies the visible text for automatic column sizing and
	// the default rendering. Cell can draw richer content using that space.
	CellText func(row, column int) string
	Cell     func(row, column int)
	Total    func(column int)
}

// SelectableLabelClicked lets text inside an action handle its own selection.
// MyGo also reports a click when a drag ends inside the same paragraph.
func SelectableLabelClicked(text ui.Element) bool {
	return selectableClicked(text, false)
}

// SelectableNumberClicked keeps a double-click selection across thousands
// separators and decimal points. A drag still selects just the dragged text.
func SelectableNumberClicked(text ui.Element) bool {
	return selectableClicked(text, true)
}

func selectableClicked(text ui.Element, number bool) bool {
	if !text.Selectable().Clicked() {
		return false
	}
	start, end := text.TextSelection()
	// MyGo finalizes its word selection on release, after DoubleClicked.
	if number && start != end && text.ClickModifiers() == 0 {
		if _, _, dragged := text.DragEnded(); !dragged {
			text.SetTextSelection(0, math.MaxInt)
		}
	}
	return start == end
}

// ScrollTable displays wrapped, centered cells in a vertically bounded table.
// Local batches are revealed as the user scrolls. A cursor-based caller can
// append the rows obtained by OnLoadMore and use Status for loading and errors.
func ScrollTable(c *ui.Context, state *ScrollTableState, o ScrollTableOptions) ui.Element {
	state.update(c, o)
	p := theme.Palette(o.Dark)
	weights := state.columnWeights(c, o)
	rowCount := o.Rows + 1
	if o.Total != nil {
		rowCount++
	}
	table := ui.Column(c).Role(ui.RoleTable).Label(o.Label).ColumnCount(len(o.Columns)).
		RowCount(rowCount).Background(p.SurfaceSolid)
	table.Children(func() {
		header := ui.Row(c).Role(ui.RoleRow).RowIndex(1).MinHeight(32).AlignItems(ui.Center).PaddingRight(12)
		chevron := o.ShowChevron && o.OnSelect != nil
		scrollTableCells(c, header, weights, ui.RoleColumnHeader, chevron, false, func(col int, box ui.Element) {
			scrollTableHeader(c, box, p, o, col)
		})

		height := o.MaxHeight
		if height <= 0 {
			height = tableMaxHeight
		}
		list := ui.List(c, &state.list, state.shown).Role(ui.RoleGroup).
			MinHeight(min(height, float32(state.shown)*40)).MaxHeight(height).
			TrackScroll(&state.position).Focusable().
			KeepScrollbars(true).Scrollbars(scrollbarActive(c, state.lastScroll)).
			PaddingRight(12)
		if state.holdShown > 0 {
			list.DrawOver(func(*ui.Painter, ui.Rect) {
				state.holdShown, state.holdPasses = 0, 0
			})
		}
		if o.RemoteMore {
			list.HandleInput(func(event ui.InputEvent) bool {
				down := event.Kind == ui.InputScroll && event.DY > 0 && !event.Momentum
				key := event.Kind == ui.InputKeyDown && !event.Repeat &&
					(event.Key == ui.KeyDown || event.Key == ui.KeyPageDown || event.Key == ui.KeyEnd)
				// A new attempt at the bottom may leave the offset as it is.
				if event.Mods == 0 && (down || key) && state.position.Y >= state.position.MaxY &&
					state.shown == o.Rows {
					state.requestNextPage(o)
				}
				return false
			})
		}
		list.Rows(func(r ui.ListRow) {
			i := r.Index
			row := ui.Row(r.Context).Role(ui.RoleRow).RowIndex(i+2).MinHeight(40).
				Padding(4, 0).AlignItems(ui.Center)
			if o.RowLabel != nil {
				row.Label(o.RowLabel(i))
			}
			if o.OnSelect != nil {
				row.Focusable().Cursor(ui.CursorPointer)
				if row.Hovered() {
					row.Background(p.RowHover)
				}
				if row.Clicked() {
					o.OnSelect(i)
				}
			}
			scrollTableSeparator(row, p.Separator)
			scrollTableCells(r.Context, row, weights, ui.RoleCell, chevron, true, func(col int, _ ui.Element) {
				switch {
				case o.Cell != nil:
					o.Cell(i, col)
				case o.CellText != nil:
					text := ui.Text(r.Context, o.CellText(i, col))
					if o.OnSelect == nil {
						text.Selectable()
					} else if SelectableLabelClicked(text) {
						o.OnSelect(i)
					}
				}
			})
		})
		if o.Total != nil {
			total := ui.Row(c).Role(ui.RoleRow).RowIndex(rowCount).MinHeight(40).
				AlignItems(ui.Center).FontWeight(600).PaddingRight(12)
			scrollTableSeparator(total, p.SeparatorStrong)
			scrollTableCells(c, total, weights, ui.RoleCell, chevron, false, func(col int, _ ui.Element) { o.Total(col) })
		}
		if o.Status != "" {
			ui.Text(c, o.Status).Role(ui.RoleStatus).FontSize(12).
				TextAlign(ui.Center).TextColor(p.TextSecondary).Padding(6)
		}
	})
	return table
}

func scrollTableHeader(c *ui.Context, box ui.Element, p theme.Tokens, o ScrollTableOptions, col int) {
	title := o.Columns[col]
	if o.OnSort == nil {
		ui.Text(c, title).FontSize(12).FontWeight(500).
			FontFeatures("tnum").TextAlign(ui.Center).TextColor(p.TextSecondary).Selectable()
		return
	}
	box.Label(title).MinHeight(32).Focusable().FocusRing(true).FocusRingColor(p.Accent).
		FocusRingOffset(-2).Cursor(ui.CursorPointer).Radius(4)
	if box.Hovered() {
		box.Background(p.RowHover)
	}
	ink := p.TextSecondary
	arrow := ""
	if col == o.SortColumn {
		ink = p.Accent
		if o.SortDescending {
			box.Sort(ui.SortDescending)
			arrow = "↓"
		} else {
			box.Sort(ui.SortAscending)
			arrow = "↑"
		}
	}
	clicked := box.Clicked()
	ui.Row(c).AlignItems(ui.Center).Gap(4).Children(func() {
		label := ui.Text(c, title).FontSize(12).FontWeight(500).TextColor(ink).Selectable()
		// A rapid second click selects a word automatically. Only an actual
		// drag should copy text instead of toggling the sort direction.
		_, _, dragged := label.DragEnded()
		if label.Clicked() {
			start, end := label.TextSelection()
			if !dragged || start == end {
				label.SetTextSelection(0, 0)
				clicked = true
			}
		}
		if arrow != "" {
			ui.Text(c, arrow).FontSize(13).TextColor(ink).Shrink(0).AccessHidden(true).IgnoreInput(true)
		}
	})
	if clicked {
		o.OnSort(col)
	}
}

func (s *ScrollTableState) update(c *ui.Context, o ScrollTableOptions) {
	if s.limit == 0 || s.key != o.Key {
		*s = ScrollTableState{key: o.Key, limit: tableBatch}
	}
	now := c.Now()
	if s.holdShown > 0 && (now != s.holdAt || s.holdPasses >= 3) {
		s.holdShown, s.holdPasses = 0, 0
	}
	before := s.shown
	scrolled := s.position.Y != s.lastPosition
	appended := false
	s.shown = min(o.Rows, s.limit)
	rowsChanged := o.Rows != s.lastRows
	revisionChanged := o.Revision != s.revision
	if rowsChanged || revisionChanged {
		if rowsChanged && !revisionChanged && o.Rows > s.lastRows && s.requested {
			s.limit = max(s.limit, before+tableBatch)
			s.shown = min(o.Rows, s.limit)
			appended = s.shown > before
		}
		s.requested, s.lastRows = false, o.Rows
		s.engaged, s.revision = false, o.Revision
	}
	width, _ := c.Size()
	if width != s.windowWidth || rowsChanged || revisionChanged {
		// MyGo's first list layout measures wrapped rows. Rebuild with
		// their measured heights so a short table can fit them.
		s.windowWidth = width
		c.AnimationFrame()
	}
	if scrolled {
		s.lastPosition = s.position.Y
		s.lastScroll = now
		s.engaged = !rowsChanged && !revisionChanged && s.position.Y > 0
	}
	if s.engaged && s.position.MaxY-s.position.Y <= tableNearEnd && !o.RemoteBusy && !o.RemoteBlocked {
		switch {
		case s.shown < o.Rows:
			s.limit += tableBatch
			s.shown = min(o.Rows, s.limit)
			appended = s.shown > before
			s.engaged = false
		default:
			s.requestNextPage(o)
		}
	}
	// MyGo's ListState.sync turns a scroll arriving at the previous bottom
	// (within 0.5 DIP of old MaxY) into an end-jump against the new row count.
	// Hold the previous row count through this frame's passes so the scroll
	// settles on the old end, then reveal the new rows on the immediate
	// animation frame without jumping past them or building extra offscreen rows.
	switch {
	case s.holdShown > 0:
		s.shown = min(s.shown, s.holdShown)
		s.holdPasses++
		c.AnimationFrame()
	case before > 0 && s.shown > before && (scrolled || appended) &&
		s.position.MaxY > 0 && s.position.Y >= s.position.MaxY-0.75:
		s.holdShown, s.holdPasses, s.holdAt = before, 1, now
		s.shown = before
		c.AnimationFrame()
	}
	s.list.Key = nil
	if o.RowKey != nil {
		s.list.Key = func(row int) any { return o.RowKey(row) }
	}
}

func scrollbarActive(c *ui.Context, lastScroll time.Time) bool {
	if idle := c.Now().Sub(lastScroll); !lastScroll.IsZero() && idle < scrollbarIdle {
		c.After(scrollbarIdle - idle)
		return true
	}
	return false
}

func (s *ScrollTableState) requestNextPage(o ScrollTableOptions) {
	if !o.RemoteMore || o.RemoteBusy || o.RemoteBlocked || s.requested || o.OnLoadMore == nil {
		return
	}
	s.engaged = false
	s.requested = o.OnLoadMore()
}

func (s *ScrollTableState) columnWeights(c *ui.Context, o ScrollTableOptions) []float32 {
	font, locale, scale := c.Theme().Font, c.Locale(), c.Preferences().TextScale
	if s.textWidths == nil || s.font != font || s.locale != locale || s.textScale != scale {
		s.textWidths = make(map[string]float32)
		s.font, s.locale, s.textScale = font, locale, scale
		s.columnRev = ""
	}
	if o.Revision != "" && o.Revision == s.columnRev && s.shown == s.columnRows &&
		slices.Equal(o.Columns, s.columnTitles) {
		return s.columnSizes
	}
	widths := make([]float32, len(o.Columns))
	var summed float32
	for col, title := range o.Columns {
		headWidth, _ := c.MeasureText(0, ui.Span{Text: title, Size: 12, Weight: 500})
		if o.OnSort != nil {
			headWidth += 16
		}
		width := max(24, headWidth)
		// A single long name may make the column roomier and still wraps
		// within it. Every other column retains room at narrow widths.
		for row := 0; o.CellText != nil && row < s.shown && width < 240; row++ {
			value := o.CellText(row, col)
			measured, ok := s.textWidths[value]
			if !ok {
				measured, _ = c.MeasureText(0, ui.Span{Text: value, Size: tableCellSize})
				if len(s.textWidths) < 8192 {
					s.textWidths[value] = measured
				}
			}
			width = max(width, measured)
		}
		widths[col] = min(width, 240)
		summed += widths[col]
	}
	for col, width := range widths {
		widths[col] = 1 + width*float32(len(widths))/summed
	}
	s.columnTitles = append(s.columnTitles[:0], o.Columns...)
	s.columnSizes, s.columnRev, s.columnRows = widths, o.Revision, s.shown
	return widths
}

func scrollTableCells(c *ui.Context, row ui.Element, weights []float32, role ui.Role, arrowSpace, arrow bool, cell func(int, ui.Element)) {
	row.Children(func() {
		for col, weight := range weights {
			box := ui.Column(c).Width(0).MinWidth(0).Grow(weight).Padding(0, 4).
				Justify(ui.Center).AlignItems(ui.Center).FontSize(tableCellSize).LineHeight(1.45).TextAlign(ui.Center).
				FontFeatures("tnum").Role(role).ColumnIndex(col + 1)
			box.Children(func() { cell(col, box) })
		}
		if arrowSpace {
			ui.Column(c).Width(14).AlignItems(ui.Center).Children(func() {
				if arrow {
					ui.Text(c, "›")
				}
			})
		}
	})
}

func scrollTableSeparator(row ui.Element, color ui.Color) {
	row.DrawOver(func(p *ui.Painter, r ui.Rect) {
		p.Fill(ui.Rect{X: r.X, Y: r.Y, W: r.W, H: 1}, color, 0)
	})
}
