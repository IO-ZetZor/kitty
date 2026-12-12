package vt

import (
	"bytes"
	"math"
	"strings"
	"testing"
)

func graphics_test_screen(t *testing.T, columns, lines, history uint) *Screen {
	t.Helper()
	s, err := NewScreen(columns, lines, history)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func put_test_image(s *Screen, g GraphicsCommand) {
	g.Action, g.Format, g.Cursor_movement = 'T', graphics_format_rgb, 1
	if g.Data_width == 0 {
		g.Data_width = 1
	}
	if g.Data_height == 0 {
		g.Data_height = 1
	}
	s.HandleGraphicsCommand(&g, bytes.Repeat([]byte{1, 2, 3}, int(g.Data_width*g.Data_height)))
}

func TestGraphicsSpatialDeleteUsesResizedPosition(t *testing.T) {
	for _, action := range []byte{'c', 'p', 'q', 'x', 'y'} {
		t.Run(string(action), func(t *testing.T) {
			s := graphics_test_screen(t, 10, 6, 8)
			s.Draw([]rune("address"))
			s.CursorPosition(1, 4)
			put_test_image(s, GraphicsCommand{Id: 42, Placement_id: 5})
			s.CursorPosition(1, 1)
			put_test_image(s, GraphicsCommand{Id: 43, Placement_id: 5, Parent_id: 42, Parent_placement_id: 5,
				Offset_from_parent_x: 2, Offset_from_parent_y: 2, Z_index: 7})
			if err := s.Resize(4, 8); err != nil {
				t.Fatal(err)
			}
			s.CursorPosition(3, 6)
			if action == 'q' {
				s.HandleGraphicsCommand(&GraphicsCommand{Action: 'd', Delete_action: 'q', X_offset: 6, Y_offset: 3, Z_index: 8}, nil)
				if got := s.grman.img_by_client_id(43); got == nil || len(got.refs) != 1 {
					t.Fatal("a different z-index selected the child")
				}
			}
			s.HandleGraphicsCommand(&GraphicsCommand{Action: 'd', Delete_action: action, X_offset: 6, Y_offset: 3, Z_index: 7}, nil)
			if got := s.grman.img_by_client_id(43); got == nil || len(got.refs) != 0 {
				t.Fatal("the child's resized footprint was missed")
			}
			if got := s.grman.img_by_client_id(42); got == nil || len(got.refs) != 1 {
				t.Fatal("deleting the child selected its parent")
			}
		})
	}
}

func TestGraphicsVisibilityDeleteAndPageErase(t *testing.T) {
	s := graphics_test_screen(t, 10, 6, 8)
	put_test_image(s, GraphicsCommand{Id: 42, Placement_id: 5})
	put_test_image(s, GraphicsCommand{Id: 43, Placement_id: 5, Parent_id: 42, Parent_placement_id: 5})
	s.Scroll(1)
	s.HandleGraphicsCommand(&GraphicsCommand{Action: 'd'}, nil)
	if got := s.grman.img_by_client_id(43); got == nil || len(got.refs) != 1 {
		t.Fatal("the visible selector removed a child wholly in history")
	}
	s.EraseInDisplay(2, false)
	if got := s.grman.img_by_client_id(43); got == nil || len(got.refs) != 1 {
		t.Fatal("page erase removed a child wholly in history")
	}
	s.ClearScrollback()
	if s.grman.img_by_client_id(43) != nil {
		t.Fatal("clearing history left the child's placement alive")
	}

	s.toggle_screen_buffer(true, true)
	s.CursorPosition(5, 1)
	put_test_image(s, GraphicsCommand{Id: 44})
	s.CursorPosition(1, 8)
	put_test_image(s, GraphicsCommand{Id: 45})
	if err := s.Resize(3, 4); err != nil {
		t.Fatal(err)
	}
	s.HandleGraphicsCommand(&GraphicsCommand{Action: 'd', Delete_action: 'A'}, nil)
	for _, id := range []uint32{44, 45} {
		if got := s.grman.img_by_client_id(id); got == nil || len(got.refs) != 1 {
			t.Fatalf("the visible selector removed clipped alternate placement %d", id)
		}
	}
	s.EraseInDisplay(2, false)
	if s.grman.img_by_client_id(44) != nil || s.grman.img_by_client_id(45) != nil {
		t.Fatal("page erase left clipped alternate placements")
	}
}

func TestGraphicsAlternateResizeKeepsGridOrigin(t *testing.T) {
	s := graphics_test_screen(t, 10, 6, 8)
	s.toggle_screen_buffer(true, true)
	NewParser(s).Parse([]byte("first\r\nsecond"))
	s.CursorPosition(1, 3)
	put_test_image(s, GraphicsCommand{Id: 42, Placement_id: 5})
	s.CursorPosition(6, 1)
	if err := s.Resize(2, 10); err != nil {
		t.Fatal(err)
	}
	img := s.grman.img_by_client_id(42)
	if img == nil || len(img.refs) != 1 || img.refs[0].start_row != 0 || img.refs[0].start_column != 2 {
		t.Fatal("the alternate image moved when resize scrolled to fit the cursor")
	}
}

func TestGraphicsResizeHistoryCoverage(t *testing.T) {
	for _, rows := range []uint32{1, 50} {
		name := "evicted"
		if rows > 1 {
			name = "partly-retained"
		}
		t.Run(name, func(t *testing.T) {
			s := graphics_test_screen(t, 10, 6, 6)
			var out bytes.Buffer
			s.Output = &out
			NewParser(s).Parse([]byte("A\r\nabcdefghij\r\nklmnopqrst\r\nuvwxyzABCD"))
			s.CursorPosition(1, 1)
			put_test_image(s, GraphicsCommand{Id: 42, Placement_id: 5, Num_cells: 1, Num_lines: rows})
			put_test_image(s, GraphicsCommand{Id: 43, Placement_id: 5, Parent_id: 42, Parent_placement_id: 5,
				Offset_from_parent_y: 30})
			if err := s.Resize(2, 1); err != nil {
				t.Fatal(err)
			}
			image := s.grman.img_by_client_id(42)
			if rows == 1 {
				if image == nil || len(image.refs) != 0 || s.grman.img_by_client_id(43) != nil {
					t.Fatal("an evicted parent or child still has a placement")
				}
				out.Reset()
				put_test_image(s, GraphicsCommand{Id: 44, Parent_id: 42, Parent_placement_id: 5})
				if !strings.Contains(out.String(), "ENOPARENT") {
					t.Fatalf("new child response: %q", out.String())
				}
				return
			}
			if image == nil || len(image.refs) != 1 {
				t.Fatal("partly retained parent was removed")
			}
			ref := image.refs[0]
			oldest := -float64(s.historybuf.Count())
			cell := s.cell_pixel_size()
			b := ref.retained_bounds(int64(ref.start_column), int64(ref.start_row), cell)
			if float64(ref.start_row) >= oldest || math.Abs(b.top-oldest) > 1e-6 || ref.src_rect.top <= 0 {
				t.Fatalf("logical row %d, surviving top %g, oldest %g, source top %g", ref.start_row, b.top, oldest, ref.src_rect.top)
			}
			src_top := ref.src_rect.top
			if err := s.Resize(6, 10); err != nil {
				t.Fatal(err)
			}
			if ref.src_rect.top < src_top {
				t.Fatalf("lost source pixels resurfaced after growing: %g -> %g", src_top, ref.src_rect.top)
			}
			child := s.grman.img_by_client_id(43)
			if child == nil || len(child.refs) != 1 {
				t.Fatal("the child of the surviving parent disappeared")
			}
			cb, ok := s.grman.resolved_bounds(child.refs[0], s.graphics_view())
			if !ok || cb.top != float64(ref.start_row+30) {
				t.Fatalf("child top %g, logical parent row %d", cb.top, ref.start_row)
			}
		})
	}
}

func TestGraphicsClearsRelativePlacementsWhenParentIsRemoved(t *testing.T) {
	for _, replace := range []bool{false, true} {
		s := graphics_test_screen(t, 10, 6, 6)
		put_test_image(s, GraphicsCommand{Id: 42, Placement_id: 5})
		put_test_image(s, GraphicsCommand{Id: 43, Placement_id: 5, Parent_id: 42, Parent_placement_id: 5})
		put_test_image(s, GraphicsCommand{Id: 44, Placement_id: 5, Parent_id: 43, Parent_placement_id: 5})
		if replace {
			put_test_image(s, GraphicsCommand{Id: 42, Placement_id: 5})
		} else {
			s.HandleGraphicsCommand(&GraphicsCommand{Action: 'd', Delete_action: 'i', Id: 42, Placement_id: 5}, nil)
		}
		if s.grman.img_by_client_id(43) != nil || s.grman.img_by_client_id(44) != nil {
			t.Fatalf("descendants survived parent removal, retransmit=%v", replace)
		}
	}
}

func TestGraphicsMarginClipsRelativePlacements(t *testing.T) {
	s := graphics_test_screen(t, 10, 7, 10)
	s.CursorPosition(4, 1)
	put_test_image(s, GraphicsCommand{Id: 42, Placement_id: 5, Num_lines: 2, Num_cells: 1})
	put_test_image(s, GraphicsCommand{Id: 43, Parent_id: 42, Parent_placement_id: 5, Offset_from_parent_y: -1})
	put_test_image(s, GraphicsCommand{Id: 44, Parent_id: 42, Parent_placement_id: 5, Offset_from_parent_y: -1, Num_cells: 1, Num_lines: 3})
	s.SetMargins(3, 6)
	s.CursorPosition(6, 1)
	s.Index()
	if img := s.grman.img_by_client_id(43); img != nil && len(img.refs) != 0 {
		t.Fatal("the child that moved entirely above the margin survived")
	}
	child := s.grman.img_by_client_id(44).refs[0]
	b, ok := s.grman.resolved_bounds(child, s.graphics_view())
	if !ok || b.top != 2 || child.parent.offset.y != -1 || math.Abs(float64(child.src_rect.top)-1.0/3) > 1e-6 {
		t.Fatalf("child geometry %+v, source crop %+v, relative offset %+v", b, child.src_rect, child.parent.offset)
	}
}

func TestGraphicsCellOffsetRoundTrip(t *testing.T) {
	s := graphics_test_screen(t, 10, 6, 6)
	s.SetCellSize(10, 20)
	put_test_image(s, GraphicsCommand{Id: 42, Cell_x_offset: 8, Cell_y_offset: 15})
	ref := s.grman.img_by_client_id(42).refs[0]
	s.SetCellSize(3, 5)
	if ref.cell_x_offset != 2 || ref.cell_y_offset != 4 {
		t.Fatalf("offsets at the small cell size: %d, %d", ref.cell_x_offset, ref.cell_y_offset)
	}
	s.SetCellSize(10, 20)
	if ref.cell_x_offset != 8 || ref.cell_y_offset != 15 {
		t.Fatalf("offsets after restoring cell size: %d, %d", ref.cell_x_offset, ref.cell_y_offset)
	}
}

func TestGraphicsUnicodeRelativeOriginFromRetainedCells(t *testing.T) {
	s := graphics_test_screen(t, 10, 6, 10)
	put_test_image(s, GraphicsCommand{Id: 42, Placement_id: 5, Unicode_placement: 1})
	put_test_image(s, GraphicsCommand{Id: 43, Parent_id: 42, Parent_placement_id: 5, Offset_from_parent_y: 3})
	s.HandleGraphicsCommand(&GraphicsCommand{Action: 'd'}, nil)
	if got := s.grman.img_by_client_id(43); got == nil || len(got.refs) != 1 {
		t.Fatal("visible deletion selected a dormant child")
	}
	s.CursorPosition(1, 3)
	NewParser(s).Parse([]byte("\x1b[38;5;42m\U0010EEEE\u0305\u0305\x1b[0m"))
	s.Scroll(2)
	s.CursorPosition(1, 1)
	NewParser(s).Parse([]byte("\x1b[38;5;42m\U0010EEEE\x1b[0m"))
	if err := s.Resize(6, 9); err != nil {
		t.Fatal(err)
	}
	s.HandleGraphicsCommand(&GraphicsCommand{Action: 'd', Delete_action: 'p', X_offset: 1, Y_offset: 2}, nil)
	if got := s.grman.img_by_client_id(43); got == nil || len(got.refs) != 0 {
		t.Fatal("delete missed the child whose origin combines a live column and a retained history row")
	}
}

func TestGraphicsUnicodeTileIdentitySurvivesReflow(t *testing.T) {
	s := graphics_test_screen(t, 10, 6, 10)
	NewParser(s).Parse([]byte("\x1b[38;5;42m\U0010EEEE\u0305\u0305\u030e\U0010EEEE\U0010EEEE\x1b[0m"))
	s.CursorPosition(1, 1)
	if err := s.Resize(6, 1); err != nil {
		t.Fatal(err)
	}
	s.GarbageCollectTextCache()
	for row := range 3 {
		seen := false
		line := s.Line(uint(row))
		scan_placeholders(line, false, func(_ int, id, _ uint32, tile placeholder_tile) {
			seen = true
			if tile.column != uint32(row+1) || id != (2<<24)|42 {
				t.Fatalf("row %d decoded to tile %+v on image %d", row, tile, id)
			}
		})
		if !seen {
			t.Fatalf("row %d lost its placeholder", row)
		}
		if row > 0 && len(line.TextAt(0)) != 1 {
			t.Fatalf("reflow modified the original placeholder text on row %d", row)
		}
	}
	// Upload after reflow. The centered image leaves tile zero blank, so the
	// first contributing tile is the implicit tile at row one.
	const id = (2 << 24) | 42
	put_test_image(s, GraphicsCommand{Id: id, Data_width: 3, Unicode_placement: 1, Num_lines: 1, Num_cells: 5})
	root := s.grman.img_by_client_id(id).refs[0]
	x, y, found := s.graphics_view().virtual_origin(root)
	if !found || x != 0 || y != 1 {
		t.Fatalf("late upload resolved to (%d, %d), found=%v", x, y, found)
	}
}

func TestGraphicsUnicodeErasedNeighborChangesTileInference(t *testing.T) {
	for _, widths := range [][]uint{{3}, {1, 3}} {
		s := graphics_test_screen(t, 4, 6, 10)
		parser := NewParser(s)
		parser.Parse([]byte("\x1b[38;5;42m\U0010EEEE\u0305\u0305\U0010EEEE\x1b[0m"))
		s.CursorPosition(1, 1)
		for _, width := range widths {
			if err := s.Resize(6, width); err != nil {
				t.Fatal(err)
			}
		}
		tile_at_second_cell := func() (column uint32) {
			scan_placeholders(s.Line(0), false, func(x int, _, _ uint32, tile placeholder_tile) {
				if x == 1 {
					column = tile.column
				}
			})
			return column
		}
		if got := tile_at_second_cell(); got != 2 {
			t.Fatalf("after resizing through %v, second cell resolved to column %d, want 2", widths, got)
		}
		parser.Parse([]byte("\x1b[1;1H\x1b[X"))
		if got := tile_at_second_cell(); got != 1 {
			t.Fatalf("after resizing through %v and erasing its neighbor, second cell resolved to column %d, want 1", widths, got)
		}
	}
}
