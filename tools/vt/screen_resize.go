// License: GPLv3 Copyright: 2026, Kovid Goyal, <kovid at kovidgoyal.net>

package vt

import (
	"fmt"
)

var _ = fmt.Print

// A cursor that was waiting to wrap and is still just past the end of a full
// row must stay there, so that the next char does not overwrite the last cell
// of the row
func keep_pending_wrap(c *Cursor, t *tracked_cursor, after_y uint, lb *LineBuf) {
	if !t.pending_wrap || after_y >= lb.ynum || c.Y >= lb.ynum {
		return
	}
	if last := &lb.cells_for_line(c.Y)[lb.xnum-1]; last.HasText() || last.W2.Is_multicell() != 0 {
		c.X = lb.xnum
	}
}

// The state of a cursor followed through a resize
type cursor_track struct {
	tracked_cursor
	before_x, before_y, after_x, after_y uint
	is_beyond_content                    bool
	num_content_lines                    uint
}

// Resize the screen, rewrapping the lines of the main screen and its history.
// A size of zero is treated as one. Returns an error if the new buffers cannot
// be allocated, the screen then keeps its old buffers.
func (self *Screen) Resize(lines, columns uint) error {
	lines, columns = max(1, lines), max(1, columns)
	self.pause_rendering(false)
	if lines == self.lines && columns == self.columns {
		return nil
	}
	image_positions := self.main_grman.collect_image_positions()
	prepare_image_positions_for_rewrap(self.main_linebuf, self.historybuf, image_positions)
	old_lines := self.lines
	is_main := self.IsMainLineBuf()
	lines_after_cursor_before_resize := self.lines - self.Cursor.Y
	cursor := &cursor_track{tracked_cursor: tracked_cursor{
		x: self.Cursor.X, y: self.Cursor.Y,
		preserve_blank_line: should_preserve_blank_output_start_line(&self.Cursor, self.linebuf),
	}}
	main_saved := &cursor_track{tracked_cursor: tracked_cursor{
		x: self.main_savepoint.cursor.X, y: self.main_savepoint.cursor.Y,
		preserve_blank_line: !is_main && self.main_savepoint.valid &&
			should_preserve_blank_output_start_line(&self.main_savepoint.cursor, self.main_linebuf),
	}}
	alt_saved := &cursor_track{tracked_cursor: tracked_cursor{
		x: self.alt_savepoint.cursor.X, y: self.alt_savepoint.cursor.Y,
		preserve_blank_line: is_main && self.alt_savepoint.valid &&
			should_preserve_blank_output_start_line(&self.alt_savepoint.cursor, self.alt_linebuf),
	}}

	var prompt_copy *LineBuf
	var num_of_prompt_lines, num_of_prompt_lines_above_cursor uint
	if is_main {
		prompt_copy = NewLineBuf(self.columns, self.lines, self.text_cache)
		num_of_prompt_lines, num_of_prompt_lines_above_cursor = self.prevent_current_prompt_from_rewrapping(prompt_copy)
	}
	// alt first as resizing main consumes the history buffer, so it must be
	// the last step that can fail
	alt_cursors := []*tracked_cursor{&alt_saved.tracked_cursor}
	if !is_main {
		alt_cursors = append(alt_cursors, &cursor.tracked_cursor)
	}
	ar := resize_screen_buffer_without_rewrap(self.alt_linebuf, lines, columns, alt_cursors)
	main_cursors := []*tracked_cursor{&main_saved.tracked_cursor}
	if is_main {
		main_cursors = append(main_cursors, &cursor.tracked_cursor)
	}
	mr, err := resize_screen_buffers(self.main_linebuf, self.historybuf, lines, columns, main_cursors, image_positions)
	if err != nil {
		return err
	}
	self.main_linebuf, self.historybuf, self.alt_linebuf = mr.lb, mr.hb, ar.lb
	if is_main {
		self.linebuf = self.main_linebuf
	} else {
		self.linebuf = self.alt_linebuf
	}
	num_content_lines_before, num_content_lines_after := ar.num_content_lines_before, ar.num_content_lines_after
	if is_main {
		num_content_lines_before, num_content_lines_after = mr.num_content_lines_before, mr.num_content_lines_after
	}
	self.main_grman.remove_all_cell_images()
	self.alt_grman.remove_all_cell_images()
	for _, c := range []*cursor_track{cursor, main_saved, alt_saved} {
		c.after_x, c.after_y = c.dest_x, c.dest_y
		c.is_beyond_content = num_content_lines_before > 0 && self.Cursor.Y >= num_content_lines_before
		c.num_content_lines = num_content_lines_after
	}

	old_columns := self.columns
	self.lines, self.columns = lines, columns
	self.margin_top, self.margin_bottom = 0, lines-1
	new_main, new_alt := make([]bool, columns), make([]bool, columns)
	init_tabstops(new_main)
	init_tabstops(new_alt)
	to_copy := min(old_columns, columns)
	copy(new_main, self.main_tabstops[:to_copy])
	copy(new_alt, self.alt_tabstops[:to_copy])
	self.main_tabstops, self.alt_tabstops = new_main, new_alt
	if is_main {
		self.tabstops = self.main_tabstops
	} else {
		self.tabstops = self.alt_tabstops
	}
	self.IsDirty = true
	self.last_visited_prompt.is_set = false
	self.clear_all_selections()
	self.Cursor.X, self.Cursor.Y = min(cursor.after_x, columns-1), min(cursor.after_y, lines-1)
	self.main_savepoint.cursor.X, self.main_savepoint.cursor.Y = min(main_saved.after_x, columns-1), min(main_saved.after_y, lines-1)
	self.alt_savepoint.cursor.X, self.alt_savepoint.cursor.Y = min(alt_saved.after_x, columns-1), min(alt_saved.after_y, lines-1)
	keep_pending_wrap(&self.main_savepoint.cursor, &main_saved.tracked_cursor, main_saved.after_y, self.main_linebuf)
	keep_pending_wrap(&self.alt_savepoint.cursor, &alt_saved.tracked_cursor, alt_saved.after_y, self.alt_linebuf)
	self.resizing_graphics = true
	if cursor.is_beyond_content {
		self.Cursor.Y = cursor.num_content_lines
		if self.Cursor.Y >= self.lines {
			self.Cursor.Y = self.lines - 1
			self.Index()
		}
	}
	if is_main && self.ScrollbackFillEnlargedWindow {
		// Rewrap can move the cursor up while leaving content below it.
		occupied_lines := max(num_content_lines_after, self.Cursor.Y+1)
		sp := self.savepoint()
		for occupied_lines < self.lines && self.lines-self.Cursor.Y > lines_after_cursor_before_resize {
			if self.historybuf.Count() == 0 {
				break
			}
			// must be done before popping the history line
			self.nuke_multiline_chars_torn_by_scroll(0, self.lines-1, false, true)
			popped, ok := self.historybuf.Pop()
			if !ok {
				break
			}
			self.index_down(0, self.lines-1, true)
			self.main_linebuf.set_line(0, popped)
			occupied_lines++
			self.Cursor.Y++
			sp.cursor.Y = min(sp.cursor.Y+1, self.lines-1)
		}
	}
	self.scrolled_by = min(self.scrolled_by, self.historybuf.Count())
	if num_of_prompt_lines > 0 {
		// Copy the old prompt lines without any reflow this prevents
		// flickering of prompt during resize. The flicker is caused by the
		// prompt being first cleared by us then sometime later redrawn by the shell.
		first_dest := self.Cursor.Y - min(self.Cursor.Y, num_of_prompt_lines_above_cursor)
		copied := min(num_of_prompt_lines, self.lines-first_dest)
		for src_line := range copied {
			line := prompt_copy.Line(src_line)
			preserve_placeholder_tiles(line)
			self.main_linebuf.set_line(first_dest+src_line, line)
		}
		first_source := int64(old_lines - num_of_prompt_lines)
		var discarded []*image_ref
		for _, pos := range image_positions {
			line := pos.source_row - first_source
			if line < 0 || line >= int64(num_of_prompt_lines) {
				continue
			}
			if line >= int64(copied) {
				discarded = append(discarded, pos.ref)
				continue
			}
			pos.ref.start_row = image_coordinate(int64(first_dest) + line + int64(pos.row_offset))
			pos.ref.start_column = pos.original_column
			pos.ref.rewrap_column_offset = 0
			pos.ref.rewrap_anchor_kind = image_anchor_cell
		}
		self.main_grman.discard_placements(discarded)
	}
	self.compact_placeholder_tiles()
	self.resizing_graphics = false
	self.main_grman.trim_history(-int64(self.historybuf.Count()), self.cell_pixel_size())
	// done last, as the prompt lines above can replace the row the cursor is on
	if !cursor.is_beyond_content {
		keep_pending_wrap(&self.Cursor, &cursor.tracked_cursor, cursor.after_y, self.linebuf)
	}
	return nil
}
