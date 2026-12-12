package vt

import (
	"math"
	"slices"
)

// Image placements, deletion, scrolling and command handling. Matches
// Displaying images, Image lifetime/scrolling and grman_handle_command() in
// graphics.c. Drawing layers are in graphics_layers.go. Smooth scroll regions
// are not ported yet.

// The size of a cell in pixels, matches CellPixelSize
type cell_pixel_size struct{ width, height uint32 }

type graphics_view struct {
	cell           cell_pixel_size
	columns, lines uint
	virtual_origin func(*image_ref) (column, row int64, found bool)
}

// The scrolling of the screen the images have to follow, matches ScrollData
type scroll_data struct {
	amt                       int32
	has_margins               bool
	margin_top, margin_bottom uint
	// The history scrolls with the screen: lines move into it (amt < 0) or are popped back from it (amt > 0)
	scroll_history bool
}

// Matches update_src_rect()
func (ref *image_ref) update_src_rect(img *graphics_image) {
	// The src rect in texture co-ords [0, 1] with origin at top-left corner of image
	ref.src_rect.left = ref.src_x / float32(img.width)
	ref.src_rect.right = (ref.src_x + ref.src_width) / float32(img.width)
	ref.src_rect.top = (ref.src_y + ref.src_height*float32(ref.retained_top)) / float32(img.height)
	ref.src_rect.bottom = (ref.src_y + ref.src_height*float32(ref.retained_bottom)) / float32(img.height)
}

// Matches update_dest_rect()
func (ref *image_ref) update_dest_rect(num_cols, num_rows uint32, cell cell_pixel_size) {
	auto_cols, auto_rows := num_cols == 0, num_rows == 0
	if auto_cols {
		if auto_rows {
			num_cols = rounded_cell_extent(float64(ref.src_width)+float64(ref.cell_x_offset), cell.width)
		} else if ref.src_height > 0 {
			height_px := float64(cell.height)*float64(num_rows) + float64(ref.cell_y_offset)
			width_px := height_px * float64(ref.src_width) / float64(ref.src_height)
			num_cols = rounded_cell_extent(width_px, cell.width)
		}
	}
	if auto_rows {
		if auto_cols {
			num_rows = rounded_cell_extent(float64(ref.src_height)+float64(ref.cell_y_offset), cell.height)
		} else if ref.src_width > 0 {
			width_px := float64(cell.width)*float64(num_cols) + float64(ref.cell_x_offset)
			height_px := width_px * float64(ref.src_height) / float64(ref.src_width)
			num_rows = rounded_cell_extent(height_px, cell.height)
		}
	}
	ref.effective_num_rows = num_rows
	ref.effective_num_cols = num_cols
}

func rounded_cell_extent(pixels float64, cell uint32) uint32 {
	return uint32(min(math.Ceil(pixels/float64(cell)), math.MaxUint32))
}

type placement_bounds struct{ left, top, right, bottom float64 }

// The rectangle the renderer uses. Effective cell counts account for cursor
// movement and can extend past it.
func (ref *image_ref) bounds(col, row int64, cell cell_pixel_size) placement_bounds {
	if ref.src_width <= 0 || ref.src_height <= 0 {
		return placement_bounds{}
	}
	cw, ch := float64(cell.width), float64(cell.height)
	x, y := float64(col)*cw, float64(row)*ch
	left, top := x+float64(ref.cell_x_offset), y+float64(ref.cell_y_offset)
	right, bottom := left+float64(ref.src_width), top+float64(ref.src_height)
	if ref.num_cols != 0 {
		right = x + float64(ref.num_cols)*cw
		bottom = top + (right-left)*float64(ref.src_height)/float64(ref.src_width)
	}
	if ref.num_rows != 0 {
		bottom = y + float64(ref.num_rows)*ch
		if ref.num_cols == 0 {
			right = left + (bottom-top)*float64(ref.src_width)/float64(ref.src_height)
		}
	}
	return placement_bounds{left / cw, top / ch, right / cw, bottom / ch}
}

func (ref *image_ref) retained_bounds(col, row int64, cell cell_pixel_size) placement_bounds {
	b := ref.bounds(col, row, cell)
	h := b.bottom - b.top
	b.top, b.bottom = b.top+h*ref.retained_top, b.top+h*ref.retained_bottom
	return b
}

func (b placement_bounds) overlaps(left, top, right, bottom float64) bool {
	return b.left < b.right && b.top < b.bottom && b.left < right && left < b.right && b.top < bottom && top < b.bottom
}

func (self *graphics_manager) root_placement(ref *image_ref) (root *image_ref, col, row int64) {
	for depth := 0; ref.parent.img != 0; depth++ {
		if depth == parent_depth_limit {
			return nil, 0, 0
		}
		img := self.img_by_internal_id(ref.parent.img)
		if img == nil {
			return nil, 0, 0
		}
		col += int64(ref.parent.offset.x)
		row += int64(ref.parent.offset.y)
		ref = img.ref_by_internal_id(ref.parent.ref)
		if ref == nil {
			return nil, 0, 0
		}
	}
	return ref, col, row
}

func (self *graphics_manager) resolved_bounds(ref *image_ref, view graphics_view) (placement_bounds, bool) {
	root, col, row := self.root_placement(ref)
	if root == nil {
		return placement_bounds{}, false
	}
	x, y := int64(root.start_column), int64(root.start_row)
	if root.is_virtual_ref {
		var found bool
		if view.virtual_origin != nil {
			x, y, found = view.virtual_origin(root)
		}
		if !found {
			return placement_bounds{}, false
		}
	}
	return ref.retained_bounds(x+col, y+row, view.cell), true
}

// Whether the ref is of an image drawn in a cell, as Unicode placeholders do
func (ref *image_ref) is_cell_image() bool { return ref.virtual_ref_id != 0 }

// Matches create_ref()
func (img *graphics_image) create_ref() *image_ref {
	img.ref_id_counter++
	ref := &image_ref{internal_id: img.ref_id_counter}
	img.refs = append(img.refs, ref)
	return ref
}

// Whether following the parents of the ref ends, with an error set if not. Matches has_good_ancestry()
func (self *graphics_manager) has_good_ancestry(ref *image_ref) bool {
	r := ref
	depth := 0
	for r.parent.img != 0 {
		if r == ref && depth != 0 {
			self.fail("ECYCLE", "This parent reference creates a cycle")
			return false
		}
		if depth++; depth > parent_depth_limit {
			self.fail("ETOODEEP", "Too many levels of parent references")
			return false
		}
		parent := self.img_by_internal_id(r.parent.img)
		if parent == nil {
			self.fail("ENOENT", "One of the ancestors of this ref with image id: %d not found", r.parent.img)
			return false
		}
		parent_ref := parent.ref_by_internal_id(r.parent.ref)
		if parent_ref == nil {
			self.fail("ENOENT", "One of the ancestors of this ref with image id: %d and ref id: %d not found", r.parent.img, r.parent.ref)
			return false
		}
		r = parent_ref
	}
	return true
}

// Place an image on the screen, the p action and the T action once the data is loaded. Returns the id of the image
// for the response. Matches handle_put_command()
func (self *graphics_manager) handle_put_command(g *GraphicsCommand, c *Cursor, img *graphics_image, cell cell_pixel_size) uint32 {
	if g.Unicode_placement != 0 && g.Parent_id != 0 {
		self.fail("EINVAL", "Put command creating a virtual placement cannot refer to a parent")
		return g.Id
	}
	if img == nil {
		if g.Id != 0 {
			img = self.img_by_client_id(g.Id)
		} else if g.Image_number != 0 {
			img = self.img_by_client_number(g.Image_number)
		}
		if img == nil {
			self.fail("ENOENT", "Put command refers to non-existent image with id: %d and number: %d", g.Id, g.Image_number)
			return g.Id
		}
	}
	if !img.root_frame_data_loaded {
		self.fail("ENOENT", "Put command refers to image with id: %d that could not load its data", g.Id)
		return img.client_id
	}
	var parent_id, parent_placement_id uint64
	if g.Parent_id != 0 {
		parent := self.img_by_client_id(g.Parent_id)
		if parent == nil {
			self.fail("ENOPARENT", "Put command refers to a parent image with id: %d that does not exist", g.Parent_id)
			return g.Id
		}
		if len(parent.refs) == 0 {
			self.fail("ENOPARENT", "Put command refers to a parent image with id: %d that has no placements", g.Parent_id)
			return g.Id
		}
		parent_ref := parent.refs[0]
		if g.Parent_placement_id != 0 {
			if parent_ref = parent.ref_by_client_id(g.Parent_placement_id); parent_ref == nil {
				self.fail("ENOPARENT", "Put command refers to a parent image placement with id: %d and placement id: %d that does not exist", g.Parent_id, g.Parent_placement_id)
				return g.Id
			}
		}
		parent_id = parent.internal_id
		parent_placement_id = parent_ref.internal_id
	}
	var ref *image_ref
	if g.Placement_id != 0 && img.client_id != 0 {
		for _, r := range img.refs {
			if r.client_id != g.Placement_id {
				continue
			}
			ref = r
			if parent_id != 0 && parent_id == img.internal_id && parent_placement_id != 0 && parent_placement_id == r.internal_id {
				self.fail("EINVAL", "Put command refers to itself as its own parent")
				return g.Id
			}
			if parent_id != 0 && parent_placement_id != 0 {
				rp, rpp := ref.parent.img, ref.parent.ref
				ref.parent.img, ref.parent.ref = parent_id, parent_placement_id
				ok := self.has_good_ancestry(ref)
				ref.parent.img, ref.parent.ref = rp, rpp
				if !ok {
					return g.Id
				}
			}
			break
		}
	}
	if ref == nil {
		ref = img.create_ref()
	}
	self.is_dirty = true
	img.atime = self.tick()
	ref.src_x = float32(g.X_offset)
	ref.src_y = float32(g.Y_offset)
	ref.src_width = float32(img.width)
	if g.Width != 0 {
		ref.src_width = float32(g.Width)
	}
	ref.src_height = float32(img.height)
	if g.Height != 0 {
		ref.src_height = float32(g.Height)
	}
	ref.src_width = min(ref.src_width, float32(img.width)-min(float32(img.width), ref.src_x)) // matches the C code for src_x > width
	ref.src_height = min(ref.src_height, float32(img.height)-min(float32(img.height), ref.src_y))
	ref.z_index = g.Z_index
	ref.start_row = int32(c.Y)
	ref.start_column = int32(c.X)
	ref.rewrap_column_offset, ref.rewrap_row_offset = 0, 0
	ref.rewrap_anchor_kind = image_anchor_cell
	ref.requested_x_offset, ref.requested_y_offset = g.Cell_x_offset, g.Cell_y_offset
	ref.cell_x_offset = min(ref.requested_x_offset, cell.width-1)
	ref.cell_y_offset = min(ref.requested_y_offset, cell.height-1)
	ref.retained_top, ref.retained_bottom = 0, 1
	ref.num_cols = g.Num_cells
	ref.num_rows = g.Num_lines
	if img.client_id != 0 {
		ref.client_id = g.Placement_id
	}
	ref.update_src_rect(img)
	ref.update_dest_rect(g.Num_cells, g.Num_lines, cell)
	ref.parent.img = parent_id
	ref.parent.ref = parent_placement_id
	ref.parent.offset.x = g.Offset_from_parent_x
	ref.parent.offset.y = g.Offset_from_parent_y
	ref.is_virtual_ref = false
	if g.Unicode_placement != 0 {
		ref.is_virtual_ref = true
		ref.start_row, ref.start_column = 0, 0
	}
	if ref.parent.img != 0 {
		if !self.has_good_ancestry(ref) {
			img.remove_ref(ref)
			self.ancestry_dirty = true
			return g.Id
		}
	} else if g.Cursor_movement != 1 && g.Unicode_placement == 0 {
		// Move the cursor, the screen will take care of ensuring it is in bounds
		c.X += uint(ref.effective_num_cols)
		if ref.effective_num_rows != 0 {
			c.Y += uint(ref.effective_num_rows) - 1
		}
	}
	return img.client_id
}

// Mark matches before removing any, so a child is tested against its parent's
// position when the command arrived.
func (self *graphics_manager) filter_refs(filter delete_filter, free_images, free_only_matched bool) {
	for _, img := range self.images {
		for _, ref := range img.refs {
			ref.selected = filter(ref, img)
		}
	}
	for _, img := range slices.Clone(self.images) {
		matched := self.remove_selected_refs(img)
		if (!free_only_matched || matched) && len(img.refs) == 0 && (free_images || img.client_id == 0) {
			self.remove_image(img)
		}
	}
	self.remove_orphaned_placements()
}

func (self *graphics_manager) remove_selected_refs(img *graphics_image) bool {
	count := len(img.refs)
	img.refs = slices.DeleteFunc(img.refs, func(ref *image_ref) bool {
		if ref.selected && !ref.is_cell_image() {
			self.ancestry_dirty = true
		}
		return ref.selected
	})
	return len(img.refs) < count
}

// Remove placements selected by filter. Images without a client id go with them.
func (self *graphics_manager) modify_refs(filter delete_filter) {
	for _, img := range slices.Clone(self.images) {
		for _, ref := range img.refs {
			ref.selected = filter(ref, img)
		}
		self.remove_selected_refs(img)
		if len(img.refs) == 0 && img.client_id == 0 && img.client_number == 0 {
			self.remove_image(img)
		}
	}
	self.remove_orphaned_placements()
}

func (self *graphics_manager) remove_orphaned_placements() {
	if !self.ancestry_dirty {
		return
	}
	for _, img := range slices.Clone(self.images) {
		had_refs := len(img.refs) > 0
		img.refs = slices.DeleteFunc(img.refs, func(ref *image_ref) bool {
			if ref.parent.img == 0 {
				return false
			}
			root, _, _ := self.root_placement(ref)
			return root == nil
		})
		if had_refs && len(img.refs) == 0 {
			self.remove_image(img)
		}
	}
	self.ancestry_dirty = false
}

func (ref *image_ref) move_by_rows(amt int32) {
	ref.start_row = int32(max(math.MinInt32, min(math.MaxInt32, int64(ref.start_row)+int64(amt))))
}

// Record what survives of the original rectangle. Relative children still
// measure from the original upper-left cell.
func (ref *image_ref) clip_to_rows(img *graphics_image, col, row int64, top, bottom float64, cell cell_pixel_size) bool {
	b := ref.bounds(col, row, cell)
	h := b.bottom - b.top
	if h <= 0 {
		return true
	}
	first := max(ref.retained_top, (top-b.top)/h)
	last := min(ref.retained_bottom, (bottom-b.top)/h)
	if first >= last {
		return true
	}
	if ref.parent.img == 0 && row-int64(ref.rewrap_row_offset) < int64(top) {
		ref.rewrap_row_offset = int32(max(math.MinInt32, row-int64(top)))
		ref.rewrap_column_offset = 0
		ref.rewrap_anchor_kind = image_anchor_cell
	}
	if first != ref.retained_top || last != ref.retained_bottom {
		ref.retained_top, ref.retained_bottom = first, last
		ref.update_src_rect(img)
	}
	return false
}

func (self *graphics_manager) trim_history(oldest_row int64, cell cell_pixel_size) {
	self.modify_refs(func(ref *image_ref, img *graphics_image) bool {
		if ref.is_virtual_ref || ref.parent.img != 0 || int64(ref.start_row) >= oldest_row {
			return false
		}
		return ref.clip_to_rows(img, int64(ref.start_column), int64(ref.start_row), float64(oldest_row), math.Inf(1), cell)
	})
}

func (self *graphics_manager) discard_placements(refs []*image_ref) {
	if len(refs) == 0 {
		return
	}
	discarded := make(map[*image_ref]bool, len(refs))
	for _, ref := range refs {
		discarded[ref] = true
	}
	self.modify_refs(func(ref *image_ref, _ *graphics_image) bool { return discarded[ref] })
}

// Matches grman_scroll_images().
func (self *graphics_manager) scroll_images(d *scroll_data, cell cell_pixel_size) {
	if !d.has_margins {
		self.modify_refs(func(ref *image_ref, _ *graphics_image) bool {
			if ref.is_virtual_ref || ref.parent.img != 0 {
				return false
			}
			b := ref.retained_bounds(int64(ref.start_column), int64(ref.start_row), cell)
			if d.amt > 0 && !d.scroll_history && b.bottom <= 0 {
				return false
			}
			ref.move_by_rows(d.amt)
			return ref.is_cell_image() && int64(ref.start_row) > int64(d.margin_bottom)
		})
		return
	}
	top, bottom := float64(d.margin_top), float64(d.margin_bottom+1)
	inside := func(ref *image_ref) bool {
		b := ref.retained_bounds(int64(ref.start_column), int64(ref.start_row), cell)
		return top <= b.top && b.bottom <= bottom && b.top < b.bottom
	}
	// Clip descendants while the roots still have their pre-scroll positions.
	for _, img := range self.images {
		for _, ref := range img.refs {
			if ref.parent.img == 0 {
				continue
			}
			ref.selected = false
			root, col, row := self.root_placement(ref)
			if root != nil && !root.is_virtual_ref && inside(root) {
				col += int64(root.start_column)
				row += int64(root.start_row) + int64(d.amt)
				ref.selected = ref.clip_to_rows(img, col, row, top, bottom, cell)
			}
		}
	}
	self.modify_refs(func(ref *image_ref, img *graphics_image) bool {
		if ref.is_virtual_ref {
			return false
		}
		if ref.parent.img != 0 {
			return ref.selected
		}
		if d.scroll_history && ref.retained_bounds(int64(ref.start_column), int64(ref.start_row), cell).bottom <= 0 {
			ref.move_by_rows(d.amt)
		} else if inside(ref) {
			ref.move_by_rows(d.amt)
			return ref.clip_to_rows(img, int64(ref.start_column), int64(ref.start_row), top, bottom, cell)
		}
		return false
	})
}

func (self *graphics_manager) has_any_images() bool { return len(self.images) > 0 }

// A full display erase includes placements clipped out of the active page.
func (self *graphics_manager) clear(all bool, view graphics_view) {
	self.filter_refs(func(ref *image_ref, _ *graphics_image) bool {
		if ref.is_virtual_ref {
			return false
		}
		if all {
			return true
		}
		bounds, resolved := self.resolved_bounds(ref, view)
		return !resolved || bounds.bottom > 0
	}, true, false)
}

// Matches grman_collect_image_positions().
func (self *graphics_manager) collect_image_positions() []tracked_image_position {
	var positions []tracked_image_position
	for _, img := range self.images {
		for _, ref := range img.refs {
			if !ref.is_virtual_ref && !ref.is_cell_image() && ref.parent.img == 0 {
				positions = append(positions, tracked_image_position{ref: ref, row_offset: ref.rewrap_row_offset})
			}
		}
	}
	return positions
}

// Matches grman_rescale()
func (self *graphics_manager) rescale(cell cell_pixel_size) {
	for _, img := range self.images {
		for _, ref := range img.refs {
			if ref.is_cell_image() {
				continue
			}
			ref.cell_x_offset = min(ref.requested_x_offset, cell.width-1)
			ref.cell_y_offset = min(ref.requested_y_offset, cell.height-1)
			ref.update_dest_rect(ref.num_cols, ref.num_rows, cell)
		}
	}
}

// The filters used to delete placements
type delete_filter = func(*image_ref, *graphics_image) bool

// A delete filter that applies f only to the refs that are neither virtual refs nor cell images
func noncell_filter(f func(*image_ref) bool) delete_filter {
	return func(ref *image_ref, _ *graphics_image) bool {
		if ref.is_virtual_ref || ref.is_cell_image() {
			return false
		}
		return f(ref)
	}
}

// Matches id_filter_func()
func id_filter(g *GraphicsCommand) delete_filter {
	return func(ref *image_ref, img *graphics_image) bool {
		if g.Id != 0 && img.client_id == g.Id {
			return g.Placement_id == 0 || ref.client_id == g.Placement_id
		}
		return false
	}
}

// Matches id_range_filter_func()
func id_range_filter(g *GraphicsCommand) func(*graphics_image) bool {
	return func(img *graphics_image) bool {
		return img.client_id != 0 && g.X_offset <= img.client_id && img.client_id <= g.Y_offset
	}
}

// Matches z_filter_func()
func z_filter(z int32) delete_filter {
	return noncell_filter(func(ref *image_ref) bool { return ref.z_index == z })
}

func (self *graphics_manager) spatial_delete_filter(action byte, g *GraphicsCommand, c *Cursor, view graphics_view) delete_filter {
	x, y := float64(g.X_offset)-1, float64(g.Y_offset)-1
	if action == 'c' || action == 'C' {
		x, y = float64(c.X), float64(c.Y)
	}
	return noncell_filter(func(ref *image_ref) bool {
		bounds, resolved := self.resolved_bounds(ref, view)
		if !resolved {
			return false
		}
		switch action {
		case 'a', 'A':
			return bounds.overlaps(0, 0, float64(view.columns), float64(view.lines))
		case 'x', 'X':
			return bounds.overlaps(x, math.Inf(-1), x+1, math.Inf(1))
		case 'y', 'Y':
			return bounds.overlaps(math.Inf(-1), y, math.Inf(1), y+1)
		case 'q', 'Q':
			return ref.z_index == g.Z_index && bounds.overlaps(x, y, x+1, y+1)
		default:
			return bounds.overlaps(x, y, x+1, y+1)
		}
	})
}

// The d action, sets is_dirty if anything on screen changed. Matches handle_delete_command()
func (self *graphics_manager) handle_delete_command(g *GraphicsCommand, c *Cursor, view graphics_view) {
	if self.currently_loading.loading_for.image_id != 0 {
		self.free_load_data()
	}
	if g.Placement_id == 0 {
		// special case freeing of images with no refs by id or number as filter_refs doesnt handle this
		var img *graphics_image
		switch g.Delete_action {
		case 'I':
			img = self.img_by_client_id(g.Id)
		case 'N':
			img = self.img_by_client_number(g.Image_number)
		case 'R':
			in_range := id_range_filter(g)
			for _, i := range slices.Clone(self.images) {
				if in_range(i) && len(i.refs) == 0 {
					self.remove_image(i)
				}
			}
		}
		if img != nil && len(img.refs) == 0 {
			self.remove_image(img)
			return
		}
	}
	// A no filter is d=a
	action := g.Delete_action
	if action == 0 {
		action = 'a'
	}
	upper := action >= 'A' && action <= 'Z'
	delete_refs := func(filter delete_filter, free_images bool) {
		self.filter_refs(filter, free_images, true)
		self.is_dirty = true
	}
	switch action {
	case 'a', 'A', 'p', 'P', 'q', 'Q', 'x', 'X', 'y', 'Y', 'c', 'C':
		delete_refs(self.spatial_delete_filter(action, g, c, view), upper)
	case 'i', 'I':
		delete_refs(id_filter(g), upper)
	case 'r', 'R':
		in_range := id_range_filter(g)
		delete_refs(func(_ *image_ref, img *graphics_image) bool { return in_range(img) }, upper)
	case 'z', 'Z':
		delete_refs(z_filter(g.Z_index), upper)
	case 'n', 'N':
		if img := self.img_by_client_number(g.Image_number); img != nil {
			count := len(img.refs)
			img.refs = slices.DeleteFunc(img.refs, func(ref *image_ref) bool { return g.Placement_id == 0 || g.Placement_id == ref.client_id })
			self.ancestry_dirty = self.ancestry_dirty || len(img.refs) < count
			if len(img.refs) == 0 && (action == 'N' || img.client_id == 0) {
				self.remove_image(img)
			}
		}
	case 'f', 'F':
		if img := self.handle_delete_frame_command(g); img != nil {
			self.remove_image(img)
			self.is_dirty = true
		}
	default:
		self.report_error("Unknown graphics command delete action: %c", g.Delete_action)
	}
}

// Handle a graphics command, returns the response to send to the client, if any, and whether anything on screen
// changed. The cursor is moved if the command places an image. Matches grman_handle_command()
func (self *graphics_manager) handle_command(g *GraphicsCommand, payload []byte, c *Cursor, view graphics_view) (ret string, is_dirty bool) {
	self.command_response = ""
	self.is_dirty = false
	if g.Id != 0 && g.Image_number != 0 {
		self.fail("EINVAL", "Must not specify both image id and image number")
		return self.finish_command_response(g, false), false
	}
	action := g.Action
	if action == 0 && self.currently_loading.loading_for.image_id != 0 && self.currently_loading.start_command.Action == 'f' {
		// A continuation chunk carries no action key, so when the chunked
		// load was started by an a=f command, route it to the frame load
		// handler rather than the add handler
		action = 'f'
	}
	switch action {
	case 0, 't', 'T', 'q':
		iid := g.Id
		q_iid := iid
		is_query := g.Action == 'q'
		if is_query {
			iid = 0
			if q_iid == 0 {
				self.report_error("Query graphics command without image id")
				return "", false
			}
		}
		if is_query && g.Report_supported != 0 {
			// A feature query transmits no image data, so it must not
			// interfere with any chunked load that is in progress
			return self.finish_command_response_with_keys(&GraphicsCommand{Id: q_iid, Quiet: g.Quiet}, true, supported_keys_for_query(g)), false
		}
		image := self.handle_add_command(g, payload, iid, is_query)
		ld := &self.currently_loading
		if ld.loading_for.image_id == 0 {
			self.free_load_data()
		}
		lg := &ld.start_command
		if g.Quiet != 0 {
			lg.Quiet = g.Quiet
		}
		self.remove_orphaned_placements()
		if lg.Action == 'T' && image != nil && image.root_frame_data_loaded {
			lc := *lg
			self.handle_put_command(&lc, c, image, view.cell)
		}
		if is_query {
			ret = self.finish_command_response(&GraphicsCommand{Id: q_iid, Quiet: g.Quiet}, image != nil)
		} else {
			ret = self.finish_command_response(lg, image != nil)
		}
		var added_image_id uint64
		if image != nil {
			added_image_id = image.internal_id
		}
		if g.Action == 'q' {
			self.remove_images(add_trim_predicate, 0)
		}
		if self.used_storage > self.storage_limit {
			self.apply_storage_quota(self.storage_limit, added_image_id)
		}
	case 'a', 'f':
		if g.Id == 0 && g.Image_number == 0 && self.currently_loading.loading_for.image_id == 0 {
			self.report_error("Add frame data command without image id or number")
			return "", false
		}
		var img *graphics_image
		switch {
		case self.currently_loading.loading_for.image_id != 0:
			img = self.img_by_internal_id(self.currently_loading.loading_for.image_id)
		case g.Id != 0:
			img = self.img_by_client_id(g.Id)
		default:
			img = self.img_by_client_number(g.Image_number)
		}
		if img == nil {
			self.fail("ENOENT", "Animation command refers to non-existent image with id: %d and number: %d", g.Id, g.Image_number)
			return self.finish_command_response(g, false), false
		}
		ag := *g
		if action == 'f' {
			ag.Action = action
			if ag.Id == 0 && ag.Image_number == 0 {
				// continuation chunk, which carries either no action
				// key or a=f, the response must identify the image
				// from the start command
				ag.Id = self.currently_loading.start_command.Id
				ag.Image_number = self.currently_loading.start_command.Image_number
			}
			img = self.handle_animation_frame_load_command(&ag, img, payload)
			if self.currently_loading.loading_for.image_id == 0 {
				self.free_load_data()
			}
			if ag.Num_lines == 0 {
				ag.Num_lines = self.currently_loading.start_command.Num_lines
			}
			if g.Quiet != 0 {
				ag.Quiet = g.Quiet
			} else {
				ag.Quiet = self.currently_loading.start_command.Quiet
			}
			ret = self.finish_command_response(&ag, img != nil)
		} else if ag.Action == 'a' {
			self.handle_animation_control_command(&ag, img)
		}
	case 'p':
		if g.Id == 0 && g.Image_number == 0 {
			self.report_error("Put graphics command without image id or number")
			return "", false
		}
		image_id := self.handle_put_command(g, c, nil, view.cell)
		rg := *g
		rg.Id = image_id
		ret = self.finish_command_response(&rg, true)
	case 'd':
		self.handle_delete_command(g, c, view)
	case 'c':
		if g.Id == 0 && g.Image_number == 0 {
			self.report_error("Compose frame data command without image id or number")
			return "", false
		}
		var img *graphics_image
		if g.Id != 0 {
			img = self.img_by_client_id(g.Id)
		} else {
			img = self.img_by_client_number(g.Image_number)
		}
		if img == nil {
			self.fail("ENOENT", "Animation command refers to non-existent image with id: %d and number: %d", g.Id, g.Image_number)
			return self.finish_command_response(g, false), false
		}
		self.handle_compose_command(g, img)
		ret = self.finish_command_response(g, true)
	default:
		self.report_error("Unknown graphics command action: %c", action)
	}
	self.remove_orphaned_placements()
	return ret, self.is_dirty
}

// Remove the placements made with Unicode placeholders. Matches grman_remove_all_cell_images()
func (self *graphics_manager) remove_all_cell_images() {
	self.filter_refs(func(ref *image_ref, _ *graphics_image) bool { return ref.is_cell_image() }, false, true)
}
