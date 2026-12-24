package components

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

func TestSelectableNumberPreservesPartialDragAndWholeDoubleClick(t *testing.T) {
	const value = "$12,345.6700"
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).AlignItems(ui.Start).Children(func() {
			SelectableNumberClicked(ui.Text(c, value).FontSize(18).FontFeatures("tnum"))
		})
	}, 320, 100)
	r, ok := tt.Find(value)
	if !ok {
		t.Fatal("missing price")
	}
	y := r.Y + r.H/2
	tt.Press(r.X+1, y)
	tt.Move(r.X+r.W/2, y)
	tt.Release(r.X+r.W/2, y)
	tt.Key(ui.Cmd, ui.KeyC)
	if got := tt.Clipboard(); !strings.HasPrefix(value, got) || !strings.Contains(got, ",") || got == value {
		t.Fatalf("partial drag in %+v copied %q", r, got)
	}
	tt.Advance(time.Second)
	for range 2 {
		tt.ClickAt(r.X+r.W*.8, y)
	}
	tt.Key(ui.Cmd, ui.KeyC)
	if got := tt.Clipboard(); got != value {
		t.Fatalf("double-click copied %q, want %q", got, value)
	}
}

func TestScrollTableFitsSharedColumnsToContent(t *testing.T) {
	long := strings.Repeat("channel-with-a-long-name / ", 12)
	for _, width := range []int{980, 1280} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			var state ScrollTableState
			values := []string{long, "$45,232.998"}
			probes, revision := 0, "catalog-1"
			tt := ui.NewTester(func(c *ui.Context) {
				ScrollTable(c, &state, ScrollTableOptions{
					Label: "Prices", Revision: revision, Columns: []string{"Source", "Amount"}, Rows: 1,
					CellText: func(_, col int) string {
						probes++
						return values[col]
					},
					Cell: func(_, col int) { ui.Text(c, values[col]).TextAlign(ui.Center) },
				})
			}, width, 620)
			source, hasSource := tt.AccessByRole(ui.RoleColumnHeader, "Source")
			amount, hasAmount := tt.AccessByRole(ui.RoleColumnHeader, "Amount")
			if !hasSource || !hasAmount {
				t.Fatalf("table headers must be accessible: Source=%v, Amount=%v", hasSource, hasAmount)
			}
			if source.Bounds.W <= amount.Bounds.W {
				t.Fatalf("long source should get a wider column: Source=%v, Amount=%v", source.Bounds, amount.Bounds)
			}
			money, ok := tt.Find(values[1])
			if !ok || money.W < 65 || money.X+money.W > float32(width) {
				t.Fatalf("amount should fit in the table: %v (found %v)", money, ok)
			}
			data, ok := tt.Find(long)
			if !ok || data.W > source.Bounds.W || data.H <= 40 ||
				data.X+data.W > source.Bounds.X+source.Bounds.W {
				t.Fatalf("long content should wrap below its header: %v (found %v)", data, ok)
			}
			before := probes
			tt.Frame()
			if probes != before {
				t.Fatalf("unchanged catalog measured %d cells again", probes-before)
			}
			values[0] = "A"
			revision = "catalog-2"
			tt.Frame()
			freshSource, _ := tt.AccessByRole(ui.RoleColumnHeader, "Source")
			if freshSource.Bounds.W >= source.Bounds.W {
				t.Fatalf("shorter source failed to free width: before %v, after %v", source.Bounds, freshSource.Bounds)
			}
		})
	}
}

func TestScrollTableRevealsOnlyTheNextBatch(t *testing.T) {
	var state ScrollTableState
	tt := ui.NewTester(func(c *ui.Context) {
		ScrollTable(c, &state, ScrollTableOptions{
			Key: "models", Label: "Usage", Columns: []string{"Model"}, Rows: 642,
			Cell: func(row, _ int) { ui.Text(c, fmt.Sprintf("model %d", row)) },
		})
	}, 980, 620)

	if got := state.shown; got != 200 {
		t.Fatalf("first batch has %d rows, want 200", got)
	}
	tt.Scroll(300, 170, 0, 100)
	if got := state.shown; got != 200 {
		t.Fatalf("scrolling near the top showed %d rows, want 200", got)
	}
	state.position.Y = state.position.MaxY - 170
	tt.Frame()
	if got := state.shown; got != 200 {
		t.Fatalf("170 DIPs from bottom showed %d rows, want 200", got)
	}
	tt.Scroll(300, 170, 0, 20)
	if got := state.shown; got != 400 {
		t.Fatalf("150 DIPs from bottom showed %d rows, want 400", got)
	}
	if got := state.position.Y; got == 0 || state.position.MaxY-got < 160 {
		t.Fatalf("append lost the scroll position: Y=%v, MaxY=%v", got, state.position.MaxY)
	}
}

func TestScrollTableRemoteEndRequestIsCoalescedAndBlocked(t *testing.T) {
	var state ScrollTableState
	loads, rows := 0, 200
	busy, blocked := false, true
	tt := ui.NewTester(func(c *ui.Context) {
		ScrollTable(c, &state, ScrollTableOptions{
			Key: "details", Label: "Details", Columns: []string{"Request"}, Rows: rows,
			RemoteMore: true, RemoteBusy: busy, RemoteBlocked: blocked,
			OnLoadMore: func() bool {
				loads++
				return true
			},
			Cell: func(row, _ int) { ui.Text(c, fmt.Sprintf("request %d", row)) },
		})
	}, 980, 620)
	tt.Scroll(300, 170, 0, 10000)
	if loads != 0 {
		t.Fatalf("blocked table requested %d pages", loads)
	}
	blocked, busy = false, true
	tt.Frame()
	if loads != 0 {
		t.Fatalf("busy table requested %d pages", loads)
	}
	busy = false
	tt.Frame()
	tt.Scroll(300, 170, 0, 20)
	tt.Frame()
	if loads != 1 {
		t.Fatalf("same set of rows requested %d pages, want 1", loads)
	}
	rows += 200
	tt.Frame()
	if loads != 1 || state.shown != 400 {
		t.Fatalf("append produced %d requests and %d rows, want 1 and 400", loads, state.shown)
	}
	tt.Scroll(300, 170, 0, 10000)
	if loads != 2 {
		t.Fatalf("next cursor was requested %d times in total, want 2", loads)
	}
}

func TestScrollTableRetriesUnacceptedPageOnlyOnNewScroll(t *testing.T) {
	var state ScrollTableState
	attempts, accepted := 0, false
	tt := ui.NewTester(func(c *ui.Context) {
		ScrollTable(c, &state, ScrollTableOptions{
			Key: "details", Label: "Details", Columns: []string{"Request"}, Rows: 200, RemoteMore: true,
			OnLoadMore: func() bool {
				attempts++
				return accepted
			},
			Cell: func(row, _ int) { ui.Text(c, fmt.Sprintf("request %d", row)) },
		})
	}, 980, 620)

	tt.Scroll(300, 170, 0, 10000)
	if attempts != 1 {
		t.Fatalf("first scroll attempted %d requests, want 1", attempts)
	}
	accepted = true
	tt.Frame()
	tt.Frame()
	if attempts != 1 {
		t.Fatalf("idle frames attempted %d requests, want 1", attempts)
	}
	tt.Scroll(300, 170, 0, 20)
	if attempts != 2 {
		t.Fatalf("a second scroll at the end attempted %d requests, want 2", attempts)
	}
	tt.Scroll(300, 170, 0, 20)
	if attempts != 2 {
		t.Fatalf("after acceptance another scroll attempted %d requests, want 2", attempts)
	}
}

func TestScrollTableRetainsStableRowAcrossRefresh(t *testing.T) {
	var state ScrollTableState
	key := "prices"
	rows := make([]string, 100)
	for i := range rows {
		rows[i] = fmt.Sprintf("catalog price %d", i)
	}
	tt := ui.NewTester(func(c *ui.Context) {
		ScrollTable(c, &state, ScrollTableOptions{
			Key: key, Label: "Prices", Columns: []string{"Name"}, Rows: len(rows),
			RowKey: func(row int) string { return rows[row] },
			Cell:   func(row, _ int) { ui.Text(c, rows[row]) },
		})
	}, 980, 620)

	tt.Scroll(300, 170, 0, 1080)
	before, ok := tt.Find("catalog price 28")
	if !ok {
		t.Fatal("expected catalog price 28 to be visible")
	}
	rows = append([]string{"newly synchronized price"}, rows...)
	tt.Frame()
	after, ok := tt.Find("catalog price 28")
	if !ok || before != after {
		t.Fatalf("anchored row moved from %v to %v (visible %v)", before, after, ok)
	}
	key = "different filter"
	tt.Frame()
	if !tt.HasText("newly synchronized price") || state.position.Y != 0 {
		t.Fatal("a different filter must restart at the top")
	}
}

func TestScrollTableDoesNotBubbleFromAChildButton(t *testing.T) {
	var state ScrollTableState
	rows, fees := 0, 0
	tt := ui.NewTester(func(c *ui.Context) {
		ScrollTable(c, &state, ScrollTableOptions{
			Label: "Model groups", Columns: []string{"Model", "Cost"}, Rows: 1,
			RowLabel: func(int) string { return "Model Alpha" },
			OnSelect: func(int) { rows++ },
			Cell: func(_, col int) {
				if col == 0 {
					ui.Text(c, "Alpha")
				} else if ui.Button(c, "Exact amount").Clicked() {
					fees++
				}
			},
		})
	}, 980, 620)
	if tt.HasText("›") {
		t.Fatal("model rows must not display a chevron")
	}
	if err := tt.Click("Exact amount"); err != nil {
		t.Fatal(err)
	}
	tt.Key(0, ui.KeyEnter)
	if rows != 0 || fees != 2 {
		t.Fatalf("cost button: drilldowns=%d, activations=%d", rows, fees)
	}
	if err := tt.Click("Alpha"); err != nil {
		t.Fatal(err)
	}
	tt.Key(0, ui.KeyEnter)
	tt.Key(0, ui.KeySpace)
	if rows != 3 || fees != 2 {
		t.Fatalf("row click and keyboard: drilldowns=%d, activations=%d", rows, fees)
	}
}

func TestScrollTableDoesNotSkipNewPageWhenScrollHitsPreviousEnd(t *testing.T) {
	t.Run("remote page append", func(t *testing.T) {
		var state ScrollTableState
		loads, rows := 0, 200
		tt := ui.NewTester(func(c *ui.Context) {
			ScrollTable(c, &state, ScrollTableOptions{
				Key: "details", Label: "Details", Revision: "q1", Columns: []string{"Request"}, Rows: rows,
				RemoteMore: true,
				OnLoadMore: func() bool {
					loads++
					return true
				},
				RowKey: func(row int) string { return fmt.Sprintf("event:%d", row) },
				Cell:   func(row, _ int) { ui.Text(c, fmt.Sprintf("request %d", row)) },
			})
		}, 980, 620)

		tt.Scroll(300, 170, 0, state.position.MaxY-100)
		if loads != 1 || state.shown != 200 {
			t.Fatalf("near end of page 1: loads=%d shown=%d, want 1 and 200", loads, state.shown)
		}
		// Page 2 finishes arriving in the same frame that the next scroll clamps at page 1's end.
		rows = 400
		tt.Scroll(300, 170, 0, 220)
		if state.shown != 400 {
			t.Fatalf("after page 2 append: shown=%d, want 400", state.shown)
		}
		if loads != 1 {
			t.Fatalf("appending page 2 jumped straight to page 3 request: loads=%d, want 1", loads)
		}
		if remaining := state.position.MaxY - state.position.Y; remaining < 7000 {
			t.Fatalf("scroll skipped page 2: Y=%v MaxY=%v (remaining=%v)", state.position.Y, state.position.MaxY, remaining)
		}
		if !tt.HasText("request 199") || tt.HasText("request 399") {
			t.Fatalf("expected page 1 tail near row 199, not row 399 (Y=%v MaxY=%v)", state.position.Y, state.position.MaxY)
		}
		tt.Scroll(300, 170, 0, 220)
		if !tt.HasText("request 203") {
			t.Fatalf("next scroll should enter page 2 around row 203 (Y=%v MaxY=%v)", state.position.Y, state.position.MaxY)
		}
		// Appending a small trailing page while hitting page 2's end must not jump or mount rows beyond overscan.
		tt.Scroll(300, 170, 0, state.position.MaxY-state.position.Y-100)
		if loads != 2 {
			t.Fatalf("near end of page 2: loads=%d, want 2", loads)
		}
		rows = 405
		tt.Scroll(300, 170, 0, 220)
		if state.shown != 405 {
			t.Fatalf("after page 3 append: shown=%d, want 405", state.shown)
		}
		if !tt.HasText("request 399") || tt.HasText("request 403") || tt.HasText("request 404") {
			t.Fatalf("page 3 append jumped past row 399 or mounted rows beyond overscan (Y=%v MaxY=%v)", state.position.Y, state.position.MaxY)
		}
	})

	t.Run("programmatic scroll hits previous end on append", func(t *testing.T) {
		var state ScrollTableState
		loads, rows := 0, 200
		tt := ui.NewTester(func(c *ui.Context) {
			ScrollTable(c, &state, ScrollTableOptions{
				Key: "details-programmatic", Label: "Details", Revision: "q1", Columns: []string{"Request"}, Rows: rows,
				RemoteMore: true,
				OnLoadMore: func() bool {
					loads++
					return true
				},
				RowKey: func(row int) string { return fmt.Sprintf("event:%d", row) },
				Cell:   func(row, _ int) { ui.Text(c, fmt.Sprintf("request %d", row)) },
			})
		}, 980, 620)

		tt.Scroll(300, 170, 0, state.position.MaxY-100)
		if loads != 1 {
			t.Fatalf("near end of page 1: loads=%d, want 1", loads)
		}
		rows = 400
		state.position.Y = state.position.MaxY
		tt.Frame()
		if state.shown != 400 || loads != 1 {
			t.Fatalf("programmatic bottom scroll on append: shown=%d loads=%d, want 400 and 1", state.shown, loads)
		}
		if remaining := state.position.MaxY - state.position.Y; remaining < 7000 {
			t.Fatalf("programmatic scroll skipped page 2: Y=%v MaxY=%v (remaining=%v)", state.position.Y, state.position.MaxY, remaining)
		}
		if !tt.HasText("request 199") || tt.HasText("request 399") {
			t.Fatalf("expected page 1 tail near row 199, not row 399 (Y=%v MaxY=%v)", state.position.Y, state.position.MaxY)
		}
	})

	t.Run("local batch reveal", func(t *testing.T) {
		var state ScrollTableState
		tt := ui.NewTester(func(c *ui.Context) {
			ScrollTable(c, &state, ScrollTableOptions{
				Key: "models", Label: "Usage", Columns: []string{"Model"}, Rows: 642,
				Cell: func(row, _ int) { ui.Text(c, fmt.Sprintf("model %d", row)) },
			})
		}, 980, 620)

		state.position.Y = state.position.MaxY - 170
		tt.Frame()
		if state.shown != 200 {
			t.Fatalf("before batch reveal: shown=%d, want 200", state.shown)
		}
		tt.Scroll(300, 170, 0, 220)
		if state.shown != 400 {
			t.Fatalf("after batch reveal: shown=%d, want 400", state.shown)
		}
		if remaining := state.position.MaxY - state.position.Y; remaining < 7000 {
			t.Fatalf("local batch reveal skipped batch 2: Y=%v MaxY=%v (remaining=%v)", state.position.Y, state.position.MaxY, remaining)
		}
		if !tt.HasText("model 199") || tt.HasText("model 399") {
			t.Fatalf("expected batch 1 tail near row 199, not row 399 (Y=%v MaxY=%v)", state.position.Y, state.position.MaxY)
		}
	})

	t.Run("mouse wheel glide hits previous end on append", func(t *testing.T) {
		var state ScrollTableState
		loads, rows := 0, 200
		tt := ui.NewTester(func(c *ui.Context) {
			ScrollTable(c, &state, ScrollTableOptions{
				Key: "details-wheel", Label: "Details", Revision: "q1", Columns: []string{"Request"}, Rows: rows,
				RemoteMore: true,
				OnLoadMore: func() bool {
					loads++
					return true
				},
				RowKey: func(row int) string { return fmt.Sprintf("event:%d", row) },
				Cell:   func(row, _ int) { ui.Text(c, fmt.Sprintf("request %d", row)) },
			})
		}, 980, 620)

		tt.Scroll(300, 170, 0, state.position.MaxY-100)
		if loads != 1 || state.shown != 200 {
			t.Fatalf("near end of page 1: loads=%d shown=%d, want 1 and 200", loads, state.shown)
		}
		// Start a wheel glide toward the previous end, then arrive with page 2 on the frame it clamps.
		tt.Wheel(300, 170, 0, 220)
		rows = 400
		tt.Advance(200 * time.Millisecond)
		if state.shown != 400 {
			t.Fatalf("after wheel append: shown=%d, want 400", state.shown)
		}
		if loads != 1 {
			t.Fatalf("wheel append triggered extra page load: loads=%d, want 1", loads)
		}
		if remaining := state.position.MaxY - state.position.Y; remaining < 7000 {
			t.Fatalf("wheel glide skipped page 2: Y=%v MaxY=%v (remaining=%v)", state.position.Y, state.position.MaxY, remaining)
		}
		if !tt.HasText("request 199") || tt.HasText("request 399") {
			t.Fatalf("expected page 1 tail near row 199, not row 399 (Y=%v MaxY=%v)", state.position.Y, state.position.MaxY)
		}
	})

	t.Run("refresh prepend at bottom keeps stable row", func(t *testing.T) {
		var state ScrollTableState
		rows := make([]string, 100)
		for i := range rows {
			rows[i] = fmt.Sprintf("catalog price %d", i)
		}
		tt := ui.NewTester(func(c *ui.Context) {
			ScrollTable(c, &state, ScrollTableOptions{
				Key: "prices", Label: "Prices", Columns: []string{"Name"}, Rows: len(rows),
				RowKey: func(row int) string { return rows[row] },
				Cell:   func(row, _ int) { ui.Text(c, rows[row]) },
			})
		}, 980, 620)

		tt.Scroll(300, 170, 0, 10000)
		before, ok := tt.Find("catalog price 99")
		if !ok {
			t.Fatal("expected last catalog price to be visible at bottom")
		}
		rows = append([]string{"newly synchronized price"}, rows...)
		tt.Frame()
		after, ok := tt.Find("catalog price 99")
		if !ok || before != after {
			t.Fatalf("anchored bottom row moved from %v to %v (visible %v)", before, after, ok)
		}
	})
}
