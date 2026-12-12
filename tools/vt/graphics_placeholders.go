package vt

import (
	"math"
	"slices"

	"github.com/kovidgoyal/kitty/tools/utils/images"
)

// Tile indices start at one. Zero means an omitted diacritic.
type placeholder_tile struct{ row, column, image_byte uint32 }

func placeholder_diacritic(ch rune) uint32 {
	if index, found := slices.BinarySearch(images.NumberToDiacritic[:], ch); found {
		return uint32(index) + 1
	}
	return 0
}

func scan_placeholders(line Line, compact bool, visit func(x int, image_id, placement_id uint32, tile placeholder_tile)) {
	cache := line.text_cache
	var prev placeholder_tile
	var prev_id, prev_placement uint32
	for x, cell := range line.Cells {
		if line.CharAt(uint(x)) != image_placeholder_char {
			prev = placeholder_tile{}
			continue
		}
		style := line.Style(uint(x))
		id, placement := style.Fg.Value(), style.Decoration_fg.Value()
		var tile placeholder_tile
		if cell.Ch.Is_idx() != 0 {
			tile = cache.placeholder_tiles[cell.Ch.Ch_or_idx()]
		}
		if tile.row == 0 || compact {
			var inferred placeholder_tile
			var chars []rune
			if cell.Ch.Is_idx() != 0 {
				chars = cache.entry(cell.Ch.Ch_or_idx())
				if len(chars) > 1 {
					inferred.row = placeholder_diacritic(chars[1])
				}
				if len(chars) > 2 {
					inferred.column = placeholder_diacritic(chars[2])
				}
				if len(chars) > 3 {
					inferred.image_byte = placeholder_diacritic(chars[3])
				}
			}
			if prev.row != 0 && id == prev_id && placement == prev_placement &&
				(inferred.row == 0 || inferred.row == prev.row) && (inferred.column == 0 || inferred.column == prev.column+1) &&
				(inferred.image_byte == 0 || inferred.image_byte == prev.image_byte) {
				inferred = placeholder_tile{prev.row, prev.column + 1, prev.image_byte}
			}
			inferred.row, inferred.column, inferred.image_byte = max(1, inferred.row), max(1, inferred.column), max(1, inferred.image_byte)
			if tile.row == 0 {
				tile = inferred
			} else if tile == inferred {
				// Use plain text so later edits can re-infer the tile from this row.
				if len(chars) == 1 && cell.W2.Is_multicell() == 0 {
					line.Cells[x].SetChar(chars[0])
				} else {
					line.Cells[x].Ch.Set_ch_or_idx(cache.GetOrInsertChars(chars))
				}
			}
		}
		if visit != nil {
			visit(x, id|(tile.image_byte-1)<<24, placement, tile)
		}
		prev, prev_id, prev_placement = tile, id, placement
	}
}

func preserve_placeholder_tiles(line Line) {
	scan_placeholders(line, false, func(x int, _, _ uint32, tile placeholder_tile) {
		cell, cache := &line.Cells[x], line.text_cache
		if cell.Ch.Is_idx() != 0 && cache.placeholder_tiles[cell.Ch.Ch_or_idx()] == tile {
			return
		}
		var scratch [24]rune
		chars := line.append_cell_text(scratch[:0], cell)
		cell.Ch.Set_ch_or_idx(cache.get_or_insert_placeholder_tile(chars, tile))
		cell.Ch.Set_is_idx(1)
	})
}

func (self *Screen) compact_placeholder_tiles() {
	if len(self.text_cache.placeholder_tiles) == 0 {
		return
	}
	main := self.main_linebuf
	for y := range self.lines {
		cells := main.cells_for_line_untracked(y)[:main.used_cells(y)]
		scan_placeholders(Line{Cells: cells, text_cache: self.text_cache}, true, nil)
	}
	history := self.historybuf
	for y := range history.Count() {
		cells := history.cells_at_untracked(history.index_of(y))
		scan_placeholders(Line{Cells: cells, text_cache: self.text_cache}, true, nil)
	}
}

// A placeholder counts toward its virtual parent's origin when its tile
// intersects the fitted image.
func virtual_image_bounds(img *graphics_image, ref *image_ref, cell cell_pixel_size) placement_bounds {
	w, h := float64(img.width)/float64(cell.width), float64(img.height)/float64(cell.height)
	if w == 0 || h == 0 {
		return placement_bounds{}
	}
	cols, rows := float64(ref.num_cols), float64(ref.num_rows)
	if cols == 0 {
		cols = math.Ceil(w)
	}
	if rows == 0 {
		rows = math.Ceil(h)
	}
	scale := min(cols/w, rows/h)
	w, h = scale*w, scale*h
	return placement_bounds{(cols - w) / 2, (rows - h) / 2, (cols + w) / 2, (rows + h) / 2}
}

type virtual_origin struct{ col, row int64 }

func (self *Screen) collect_virtual_origins(cell cell_pixel_size) map[*image_ref]virtual_origin {
	images_by_id := make(map[uint32]*graphics_image)
	virtual_bounds := make(map[*image_ref]placement_bounds)
	for _, img := range self.grman.images {
		for _, ref := range img.refs {
			if ref.is_virtual_ref {
				if images_by_id[img.client_id] == nil {
					images_by_id[img.client_id] = img
				}
				virtual_bounds[ref] = virtual_image_bounds(img, ref, cell)
			}
		}
	}
	origins := make(map[*image_ref]virtual_origin)
	if len(virtual_bounds) == 0 {
		return origins
	}
	scan_line := func(line Line, row int64) {
		scan_placeholders(line, false, func(x int, image_id, placement_id uint32, tile placeholder_tile) {
			img := images_by_id[image_id]
			if img == nil {
				return
			}
			for _, ref := range img.refs {
				if ref.is_virtual_ref && (placement_id == 0 || ref.client_id == placement_id) {
					tile_x, tile_y := float64(tile.column-1), float64(tile.row-1)
					if virtual_bounds[ref].overlaps(tile_x, tile_y, tile_x+1, tile_y+1) {
						col, y := int64(x), row
						if prev, seen := origins[ref]; seen {
							col, y = min(col, prev.col), min(y, prev.row)
						}
						origins[ref] = virtual_origin{col, y}
					}
					break
				}
			}
		})
	}
	for y := range self.lines {
		scan_line(Line{Cells: self.linebuf.cells_for_line_readonly(y), text_cache: self.text_cache}, int64(y))
	}
	if self.IsMainLineBuf() {
		history := self.historybuf
		for y := range history.Count() {
			scan_line(history.line_at_readonly(history.index_of(y)), -int64(y)-1)
		}
	}
	return origins
}
