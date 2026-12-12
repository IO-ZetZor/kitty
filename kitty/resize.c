/*
 * resize.c
 * Copyright (C) 2024 Kovid Goyal <kovid at kovidgoyal.net>
 *
 * Distributed under terms of the GPL3 license.
 */

#include "resize.h"
#include "lineops.h"

#define NAME bg_freq_map
#define KEY_TY uint32_t
#define VAL_TY uint32_t
#define HASH_FN vt_hash_integer
#define CMPR_FN vt_cmpr_integer
#include "kitty-verstable.h"

typedef struct Rewrap {
    struct {
        LineBuf *lb;
        HistoryBuf *hb;
        index_type x, y, hb_count;
        Line line, scratch_line;
    } src, dest;
    ANSIBuf *as_ansi_buf;
    TrackCursor *cursors;
    TrackImagePosition *image_positions;
    TrackImagePosition *pending_image_boundaries;
    size_t num_image_positions;
    LineBuf *sb;

    index_type num_content_lines_before, src_x_limit, last_dest_copy_end;
    bool prev_src_line_ended_with_wrap, current_src_line_has_multline_cells, current_dest_line_has_multiline_cells;
    bool dest_line_from_linebuf, src_is_in_linebuf;
    bool consume_src_hb;
    // the src line continues the dest row and has a bidi record, which the row takes when it has none once a cell of the
    // continuation is copied onto it
    bool join_bidi_record;

} Rewrap;

static void
setup_line(TextCache *tc, index_type xnum, Line *l) {
    l->text_cache = tc;
    l->xnum = xnum;
}

#define src_xnum (r->src.lb->xnum)
#define dest_xnum (r->dest.lb->xnum)

static index_type
rewrap_line_width(const CPUCell *cells, index_type width) {
    while (width) {
        const CPUCell *last = cells + width - 1;
        if (cell_has_text(last) || (!last->is_multicell && last->natural_width)) break;
        width--;
    }
    return width;
}

static void
exclude_empty_lines_at_bottom(Rewrap *r) {
    LineBuf *lb = r->src.lb;
    for (index_type y = lb->ynum; y; y--) {
        if (rewrap_line_width(linebuf_cpu_cells_for_line(lb, y - 1), lb->xnum)) {
            r->num_content_lines_before = y;
            break;
        }
    }
    for (const TrackCursor *t = r->cursors; !t->is_sentinel; t++) {
        if (t->preserve_blank_line && t->y < lb->ynum) r->num_content_lines_before = MAX(r->num_content_lines_before, t->y + 1);
    }
}

static void
init_src_line_basic(Rewrap *r, index_type y, Line *dest, bool update_state) {
    if (r->src_is_in_linebuf) {
        linebuf_init_line_at(r->src.lb, y - r->src.hb_count, dest);
    } else if (y >= r->src.hb_count) {
        if (update_state) r->src_is_in_linebuf = true;
        linebuf_init_line_at(r->src.lb, y - r->src.hb_count, dest);
    } else {
        // historybuf_init_line uses reverse indexing
        historybuf_init_line(r->src.hb, r->src.hb->count - y - 1, dest);
    }
}

static const CPUCell *
cells_for_image_anchor(LineBuf *lb, HistoryBuf *hb, int64_t row) {
    if (row >= 0) return row < lb->ynum ? linebuf_cpu_cells_for_line(lb, (index_type)row) : NULL;
    if (!hb || -row > hb->count) return NULL;
    Line line = {.xnum = hb->xnum, .text_cache = hb->text_cache};
    historybuf_init_line(hb, (index_type)(-row - 1), &line);
    return line.cpu_cells;
}

static int32_t
image_coordinate(int64_t value) {
    return (int32_t)MIN(INT32_MAX, MAX(INT32_MIN, value));
}

static int
compare_image_anchors(const void *a, const void *b) {
    const TrackImagePosition *pa = a, *pb = b;
    if (pa->source_row != pb->source_row) return pa->source_row < pb->source_row ? -1 : 1;
    return (pa->source_column > pb->source_column) - (pa->source_column < pb->source_column);
}

enum { IMAGE_ANCHOR_KIND_MASK = 3, IMAGE_ANCHOR_ORIGIN_IN_SPAN = 4 };

void
prepare_image_positions_for_rewrap(LineBuf *lb, HistoryBuf *hb, TrackImagePosition *positions, size_t count) {
    if (!count) return;
    for (size_t i = 0; i < count; i++) {
        TrackImagePosition *p = positions + i;
        p->source_row = (int64_t)*p->row - p->row_offset;
        p->original_column = *p->column;
        p->source_column = (int64_t)p->original_column - *p->column_offset;
        p->dest_column_offset = *p->column_offset;
        p->dest_anchor_kind = *p->anchor_kind & IMAGE_ANCHOR_KIND_MASK;
        p->dest_row = -1;
        p->next_boundary = NULL;
        const CPUCell *cells = cells_for_image_anchor(lb, hb, p->source_row);
        if (!cells) continue;
        const index_type width = rewrap_line_width(cells, lb->xnum);
        const CPUCell *prev = cells_for_image_anchor(lb, hb, p->source_row - 1);
        const bool continued = prev && prev[lb->xnum - 1].next_char_was_wrapped;
        const int64_t x = p->source_column;
        const bool in_span = p->original_column >= 0 && (int64_t)p->original_column < width;
        if (in_span == !!(*p->anchor_kind & IMAGE_ANCHOR_ORIGIN_IN_SPAN)) {
            if (p->dest_anchor_kind == IMAGE_ANCHOR_LINE_START && !continued && !x) continue;
            if (p->dest_anchor_kind == IMAGE_ANCHOR_BOUNDARY && x >= 0 && x <= width) continue;
            if (p->dest_anchor_kind == IMAGE_ANCHOR_CELL && p->dest_column_offset && x >= 0 && x < width) continue;
        }
        p->dest_column_offset = 0;
        p->dest_anchor_kind = IMAGE_ANCHOR_CELL;
        p->source_column = p->original_column;
        if (in_span) continue;
        if (!continued) {
            p->source_column = 0;
            p->dest_anchor_kind = IMAGE_ANCHOR_LINE_START;
        } else if (width && p->original_column >= 0) {
            p->source_column = width - 1;
        } else {
            p->source_column = 0;
            p->dest_anchor_kind = IMAGE_ANCHOR_BOUNDARY;
        }
        p->dest_column_offset = image_coordinate((int64_t)p->original_column - p->source_column);
    }
    qsort(positions, count, sizeof(*positions), compare_image_anchors);
}

static bool
init_src_line(Rewrap *r) {
    bool newline_needed = !r->prev_src_line_ended_with_wrap;
    init_src_line_basic(r, r->src.y, &r->src.line, true);
    r->src_x_limit = rewrap_line_width(r->src.line.cpu_cells, src_xnum);
    r->prev_src_line_ended_with_wrap = r->src.line.cpu_cells[src_xnum - 1].next_char_was_wrapped;
    r->src.line.cpu_cells[src_xnum - 1].next_char_was_wrapped = false;
    r->src.x = 0;
    r->current_src_line_has_multline_cells = false;
    for (index_type i = 0; i < r->src_x_limit; i++)
        if (r->src.line.cpu_cells[i].is_multicell && r->src.line.cpu_cells[i].scale > 1) {
            r->current_src_line_has_multline_cells = true;
            break;
        }
    return newline_needed;
}

#define set_dest_line_attrs(dest_y)                     \
    r->dest.lb->line_attrs[dest_y] = r->src.line.attrs; \
    r->src.line.attrs.prompt_kind = UNKNOWN_PROMPT_KIND;

static LineAttrs *
dest_row_attrs(Rewrap *r) {
    return r->dest_line_from_linebuf ? r->dest.lb->line_attrs + r->dest.y : historybuf_attrs(r->dest.hb, 0);
}

static inline void
merge_cell_flags(LineAttrs *dest, LineAttrs src) {
    dest->bidi_may_reorder |= src.bidi_may_reorder;
    dest->has_image_placeholders |= src.has_image_placeholders;
}

static void
first_dest_line(Rewrap *r) {
    if (r->src.hb_count) {
        historybuf_next_dest_line(r->dest.hb, r->as_ansi_buf, &r->src.line, 0, &r->dest.line, false);
        r->src.line.attrs.prompt_kind = UNKNOWN_PROMPT_KIND;
    } else {
        r->dest_line_from_linebuf = true;
        linebuf_init_line_at(r->dest.lb, 0, &r->dest.line);
        set_dest_line_attrs(0);
    }
}

static void
move_placed_cursors_up(Rewrap *r) {
    // the rows written so far moved up by one, the cursors placed on them must follow
    for (TrackCursor *t = r->cursors; !t->is_sentinel; t++) {
        if (t->placed && t->dest_y) t->dest_y--;
    }
}

static index_type
linebuf_next_dest_line(Rewrap *r, bool continued) {
#define dest_y r->dest.y
    LineBuf *dest = r->dest.lb;
    linebuf_set_last_char_as_continuation(dest, dest_y, continued);
    if (dest_y >= dest->ynum - 1) {
        linebuf_index(dest, 0, dest->ynum - 1);
        if (r->dest.hb != NULL) {
            linebuf_init_line(dest, dest->ynum - 1);
            dest->line->attrs.has_dirty_text = true;
            historybuf_add_line(r->dest.hb, dest->line, r->as_ansi_buf);
            historybuf_note_bidi(r->dest.hb, dest->line->attrs);
        }
        linebuf_clear_line(dest, dest->ynum - 1, true);
        move_placed_cursors_up(r);
    } else dest_y++;
    linebuf_init_line_at(dest, dest_y, &r->dest.line);
    set_dest_line_attrs(dest_y);
    return dest_y;
#undef dest_y
}


static void
keep_copied_padding(Rewrap *r) {
    if (r->last_dest_copy_end) {
        // Mark a copied blank as padding, not an unwritten gap.
        CPUCell *last = r->dest.line.cpu_cells + r->last_dest_copy_end - 1;
        if (!cell_has_text(last) && !last->is_multicell) last->natural_width = true;
    }
}

static void
next_dest_line(Rewrap *r, bool continued) {
    keep_copied_padding(r);
    r->last_dest_copy_end = 0;
    r->dest.x = 0;
    // the new row has the attrs of the src line
    r->join_bidi_record = false;
    r->current_dest_line_has_multiline_cells = false;
    if (r->dest_line_from_linebuf) {
        r->dest.y = linebuf_next_dest_line(r, continued);
    } else if (r->src_is_in_linebuf) {
        r->dest_line_from_linebuf = true;
        r->dest.y = 0;
        linebuf_init_line_at(r->dest.lb, 0, &r->dest.line);
        set_dest_line_attrs(0);
        if (continued && r->dest.hb && r->dest.hb->count) {
            historybuf_init_line(r->dest.hb, 0, r->dest.hb->line);
            r->dest.hb->line->cpu_cells[dest_xnum - 1].next_char_was_wrapped = true;
        }
    } else {
        r->dest.y = historybuf_next_dest_line(r->dest.hb, r->as_ansi_buf, &r->src.line, r->dest.y, &r->dest.line, continued);
        r->src.line.attrs.prompt_kind = UNKNOWN_PROMPT_KIND;
    }
    if (r->sb->line_attrs[0].has_dirty_text) {
        CPUCell *cpu_cells;
        linebuf_init_cells(r->sb, 0, &cpu_cells, NULL);
        memcpy(r->dest.line.cpu_cells, cpu_cells, dest_xnum * sizeof(cpu_cells[0]));
        merge_cell_flags(dest_row_attrs(r), r->sb->line_attrs[0]);
        r->current_dest_line_has_multiline_cells = true;
    }
    linebuf_index(r->sb, 0, r->sb->ynum - 1);
    if (r->sb->line_attrs[r->sb->ynum - 1].has_dirty_text) { linebuf_clear_line(r->sb, r->sb->ynum - 1, true); }
}

static void
update_tracked_cursors(Rewrap *r, index_type num_cells, index_type src_y, index_type dest_y, index_type x_limit) {
    if (!r->src_is_in_linebuf) return;
    src_y -= r->src.hb_count;
    for (TrackCursor *t = r->cursors; !t->is_sentinel; t++) {
        if (t->y == src_y && r->src.x <= t->x && (t->x < r->src.x + num_cells || t->x >= x_limit)) {
            t->dest_y = dest_y;
            t->dest_x = r->dest.x + (t->x - r->src.x);
            t->pending_wrap = t->dest_x == dest_xnum;
            if (t->dest_x > dest_xnum) t->dest_x = dest_xnum;
            t->placed = true;
        }
    }
}

static size_t
first_tracked_image(const Rewrap *r, int64_t row, int64_t column) {
    const size_t count = r->num_image_positions;
    const TrackImagePosition *positions = r->image_positions;
    if (!count || row < positions[0].source_row || row > positions[count - 1].source_row) return count;
    size_t lo = 0, hi = count;
    while (lo < hi) {
        const size_t mid = lo + (hi - lo) / 2;
        const TrackImagePosition *p = positions + mid;
        if (p->source_row < row || (p->source_row == row && p->source_column < column)) lo = mid + 1;
        else hi = mid;
    }
    return lo;
}

static int64_t
absolute_dest_row(const Rewrap *r) {
    return (int64_t)r->dest.hb->num_pushed + (r->dest_line_from_linebuf ? (int64_t)r->dest.y : -1);
}

static void
finish_image_boundaries(Rewrap *r) {
    TrackImagePosition *p = r->pending_image_boundaries;
    if (!p) return;
    const int64_t row = absolute_dest_row(r);
    for (; p; p = p->next_boundary) {
        p->dest_row = row;
        p->dest_column = r->dest.x;
    }
    r->pending_image_boundaries = NULL;
}

static void
queue_image_boundary(Rewrap *r, TrackImagePosition *p) {
    p->dest_anchor_kind = IMAGE_ANCHOR_BOUNDARY;
    p->next_boundary = r->pending_image_boundaries;
    r->pending_image_boundaries = p;
}

static void
track_copied_images(Rewrap *r, index_type src_y, index_type dest_row_offset, index_type num_cells, bool copied) {
    const int64_t row = (int64_t)src_y - r->src.hb_count;
    const int64_t end = (int64_t)r->src.x + num_cells;
    if (copied && !dest_row_offset) {
        finish_image_boundaries(r);
        r->last_dest_copy_end = r->dest.x + num_cells;
    }
    size_t i = first_tracked_image(r, row, r->src.x);
    for (; i < r->num_image_positions; i++) {
        TrackImagePosition *p = r->image_positions + i;
        if (p->source_row != row || p->source_column >= end) break;
        if (p->dest_row >= 0 || p->dest_anchor_kind == IMAGE_ANCHOR_LINE_START) continue;
        if (copied) {
            p->dest_row = absolute_dest_row(r) + dest_row_offset;
            p->dest_column = (int64_t)r->dest.x + p->source_column - r->src.x;
        } else {
            // Defer this image until the next copied cell sets its row boundary.
            queue_image_boundary(r, p);
        }
    }
}

static void
track_hard_line_starts(Rewrap *r) {
    const int64_t row = (int64_t)r->src.y - r->src.hb_count;
    for (size_t i = first_tracked_image(r, row, 0); i < r->num_image_positions; i++) {
        TrackImagePosition *p = r->image_positions + i;
        if (p->source_row != row || p->source_column) break;
        if (p->dest_anchor_kind != IMAGE_ANCHOR_LINE_START) continue;
        p->dest_row = absolute_dest_row(r);
        p->dest_column = 0;
    }
}

static void
track_line_end_boundaries(Rewrap *r) {
    const int64_t row = (int64_t)r->src.y - r->src.hb_count;
    for (size_t i = first_tracked_image(r, row, r->src_x_limit); i < r->num_image_positions; i++) {
        TrackImagePosition *p = r->image_positions + i;
        if (p->source_row != row) break;
        if (p->dest_row < 0 && p->dest_anchor_kind == IMAGE_ANCHOR_BOUNDARY) queue_image_boundary(r, p);
    }
}

static bool
find_space_in_dest_line(Rewrap *r, index_type num_cells) {
    while (r->dest.x + num_cells <= dest_xnum) {
        index_type before = r->dest.x;
        for (index_type x = r->dest.x; x < r->dest.x + num_cells; x++) {
            if (r->dest.line.cpu_cells[x].is_multicell) {
                // past the cells of the char, which can be partial
                r->dest.x = multicell_char_columns(r->dest.line.cpu_cells, dest_xnum, x).limit;
                break;
            }
        }
        if (before == r->dest.x) return true;
    }
    return false;
}

static void
find_space_in_dest(Rewrap *r, index_type num_cells) {
    while (!find_space_in_dest_line(r, num_cells)) next_dest_line(r, true);
}

static void
track_cursor_on_blank_line(Rewrap *r) {
    if (!r->src_is_in_linebuf) return;
    const index_type y = r->src.y - r->src.hb_count;
    for (const TrackCursor *t = r->cursors; !t->is_sentinel; t++) {
        if (t->preserve_blank_line && t->y == y) {
            find_space_in_dest(r, 1);
            update_tracked_cursors(r, 0, r->src.y, r->dest.y, 0);
            break;
        }
    }
}

static void
copy_range(Line *src, index_type src_at, Line *dest, index_type dest_at, index_type num) {
    // render data is not copied as all rewrapped lines are marked dirty
    memcpy(dest->cpu_cells + dest_at, src->cpu_cells + src_at, num * sizeof(CPUCell));
}

// A continuation joined onto a destination row without a bidi record brings its own
static void
join_bidi_record(Rewrap *r) {
    r->join_bidi_record = false;
    LineAttrs *a = dest_row_attrs(r);
    if (a->bidi_stamp != BIDI_STAMP_NONE) return;
    line_attrs_set_bidi(a, r->src.line.attrs);
    if (!r->dest_line_from_linebuf) r->dest.hb->bidi_stamped = true;
}

// Merge placeholder and bidi flags when a continuation joins an existing row.
static inline void
carry_cell_flags(Rewrap *r) {
    const LineAttrs attrs = r->src.line.attrs;
    if (attrs.bidi_may_reorder || attrs.has_image_placeholders) merge_cell_flags(dest_row_attrs(r), attrs);
}

static void
copy_multiline_extra_lines(Rewrap *r, index_type mc_width, index_type num_rows) {
    // Copy the rows below the first of the multicell char at the src and dest
    // positions, num_rows in all, which src_rows_continuing_char() has checked
    // are present in src. The bound is kept so that this never reads out of bounds.
    const index_type num_src_lines = r->src.hb_count + r->src.lb->ynum;
    for (index_type i = 1; i < num_rows && i <= r->sb->ynum && r->src.y + i < num_src_lines; i++) {
        init_src_line_basic(r, r->src.y + i, &r->src.scratch_line, false);
        linebuf_init_line_at(r->sb, i - 1, &r->dest.scratch_line);
        linebuf_mark_line_dirty(r->sb, i - 1);
        copy_range(&r->src.scratch_line, r->src.x, &r->dest.scratch_line, r->dest.x, mc_width);
        merge_cell_flags(r->sb->line_attrs + i - 1, r->src.scratch_line.attrs);
        update_tracked_cursors(r, mc_width, r->src.y + i, r->dest.y + i, src_xnum + 10000 /* ensure cursor is moved only if in region being copied */);
        track_copied_images(r, r->src.y + i, i, mc_width, true);
    }
}

static index_type
src_rows_continuing_char(Rewrap *r, MulticellColumns cols, int step, index_type max) {
    // The number of src rows, up to max, below the current one when step is 1
    // and above it when step is -1, that continue the multicell char whose
    // cells in the current row are in the columns cols, with the same columns.
    // Chars can be partial, with some of their rows scrolled off, torn, or
    // drawn partially, so rows are not trusted to be present.
    const CPUCell ref = r->src.line.cpu_cells[cols.start];
    const int64_t num_src_lines = r->src.hb_count + r->src.lb->ynum;
    for (index_type n = 0; n < max; n++) {
        const int dy = step * (int)(n + 1);
        const int64_t y = (int64_t)r->src.y + dy;
        if (y < 0 || y >= num_src_lines) return n;
        // The src row is got from where it is, regardless of how far the
        // copying has progressed, as the row above can be in the history
        // while the current one is in the linebuf. src is not modified while
        // copying, so the rows above are intact.
        if (y >= (int64_t)r->src.hb_count) linebuf_init_line_at(r->src.lb, (index_type)(y - r->src.hb_count), &r->src.scratch_line);
        else historybuf_init_line(r->src.hb, r->src.hb->count - (index_type)y - 1, &r->src.scratch_line);
        const CPUCell *other = r->src.scratch_line.cpu_cells;
        if (!continues_multicell_char(other + cols.start, &ref, (index_type)((int)ref.y + dy))) return n;
        const MulticellColumns ocols = multicell_char_columns(other, src_xnum, cols.start);
        if (ocols.start != cols.start || ocols.limit != cols.limit) return n;
    }
    return max;
}

static void
multiline_copy_src_to_dest(Rewrap *r) {
    CPUCell *c;
    index_type mc_width;
    while (r->src.x < r->src_x_limit) {
        c = &r->src.line.cpu_cells[r->src.x];
        index_type num_rows = 1;
        if (c->is_multicell) {
            // The char can be partial, missing some of its columns or rows,
            // so only the cells that actually continue it are copied, as a
            // block, from the top row of the part of it present
            const MulticellColumns cols = multicell_char_columns(r->src.line.cpu_cells, src_xnum, r->src.x);
            mc_width = cols.limit - r->src.x;
            if (mc_width > dest_xnum) {
                update_tracked_cursors(r, mc_width, r->src.y, r->dest.y, r->src_x_limit);
                track_copied_images(r, r->src.y, 0, mc_width, false);
                r->src.x += mc_width;
                continue;
            }
            if (c->y && src_rows_continuing_char(r, cols, -1, 1)) {
                // copied with the row above
                r->src.x += mc_width;
                continue;
            }
            if (c->scale > c->y + 1u) num_rows += src_rows_continuing_char(r, cols, 1, c->scale - c->y - 1u);
        } else mc_width = 1;
        find_space_in_dest(r, mc_width);
        copy_range(&r->src.line, r->src.x, &r->dest.line, r->dest.x, mc_width);
        if (UNLIKELY(r->join_bidi_record)) join_bidi_record(r);
        carry_cell_flags(r);
        update_tracked_cursors(r, mc_width, r->src.y, r->dest.y, r->src_x_limit);
        track_copied_images(r, r->src.y, 0, mc_width, true);
        if (num_rows > 1) copy_multiline_extra_lines(r, mc_width, num_rows);
        r->src.x += mc_width;
        r->dest.x += mc_width;
    }
}


static void
fast_copy_src_to_dest(Rewrap *r) {
    CPUCell *c;
    while (r->src.x < r->src_x_limit) {
        if (r->dest.x >= dest_xnum) {
            c = &r->src.line.cpu_cells[r->src.x];
            if (c->is_multicell && mcd_x_limit(c) - c->x > dest_xnum) {
                // Copy a glyph wider than a destination row.
                multiline_copy_src_to_dest(r);
                return;
            }
            next_dest_line(r, true);
            if (r->current_dest_line_has_multiline_cells) {
                multiline_copy_src_to_dest(r);
                return;
            }
        }
        index_type num = MIN(r->src_x_limit - r->src.x, dest_xnum - r->dest.x);
        if (num && (c = &r->src.line.cpu_cells[r->src.x + num - 1])->is_multicell && c->x != mcd_x_limit(c) - 1) {
            // we have a split multicell at the right edge of the copy region
            multiline_copy_src_to_dest(r);
            return;
        }
        copy_range(&r->src.line, r->src.x, &r->dest.line, r->dest.x, num);
        if (UNLIKELY(r->join_bidi_record)) join_bidi_record(r);
        carry_cell_flags(r);
        update_tracked_cursors(r, num, r->src.y, r->dest.y, r->src_x_limit);
        track_copied_images(r, r->src.y, 0, num, true);
        r->src.x += num;
        r->dest.x += num;
    }
}


static void
rewrap(Rewrap *r) {
    r->src.hb_count = r->src.hb ? r->src.hb->count : 0;
    // Fast path
    if (r->dest.lb->xnum == r->src.lb->xnum && r->dest.lb->ynum == r->src.lb->ynum) {
        memcpy(r->dest.lb->line_map, r->src.lb->line_map, sizeof(index_type) * r->src.lb->ynum);
        memcpy(r->dest.lb->line_attrs, r->src.lb->line_attrs, sizeof(LineAttrs) * r->src.lb->ynum);
        memcpy(r->dest.lb->cpu_cell_buf, r->src.lb->cpu_cell_buf, (size_t)r->src.lb->xnum * r->src.lb->ynum * sizeof(CPUCell));
        memcpy(r->dest.lb->render_cell_buf, r->src.lb->render_cell_buf, (size_t)r->src.lb->xnum * r->src.lb->ynum * sizeof(RenderCell));
        r->num_content_lines_before = r->src.lb->ynum;
        if (r->dest.hb && r->src.hb) historybuf_fast_rewrap(r->dest.hb, r->src.hb, r->src.hb->count, r->consume_src_hb);
        r->dest.y = r->src.lb->ynum - 1;
        return;
    }

    setup_line(r->src.lb->text_cache, src_xnum, &r->src.line);
    setup_line(r->src.lb->text_cache, dest_xnum, &r->dest.line);
    setup_line(r->src.lb->text_cache, src_xnum, &r->src.scratch_line);
    setup_line(r->src.lb->text_cache, dest_xnum, &r->dest.scratch_line);

    exclude_empty_lines_at_bottom(r);

    index_type source_live_rows = r->num_content_lines_before;
    // Count erased continuation rows that still belong to the preceding line.
    while (source_live_rows < r->src.lb->ynum) {
        const CPUCell *prev = cells_for_image_anchor(r->src.lb, r->src.hb, (int64_t)source_live_rows - 1);
        if (!prev || !prev[src_xnum - 1].next_char_was_wrapped) break;
        source_live_rows++;
    }
    for (; r->src.y < source_live_rows + r->src.hb_count; r->src.y++) {
        if (init_src_line(r)) {
            finish_image_boundaries(r);
            if (r->src.y) next_dest_line(r, false);
            else first_dest_line(r);
            track_hard_line_starts(r);
        } else r->join_bidi_record = line_has_bidi_record(&r->src.line.attrs, &r->src.line);
        if (!r->src_x_limit) track_cursor_on_blank_line(r);
        else if (r->current_src_line_has_multline_cells || r->current_dest_line_has_multiline_cells) multiline_copy_src_to_dest(r);
        else fast_copy_src_to_dest(r);
        track_line_end_boundaries(r);
    }
    finish_image_boundaries(r);
    keep_copied_padding(r);
    // The lower rows of multiline chars are written to dest from sb when moving to
    // the next dest line. If the src ended without that happening, for example,
    // because the lines after a multiline char were continuations that fit on
    // its first row, write out the remaining rows.
    for (index_type i = 0; i < r->sb->ynum && r->sb->line_attrs[0].has_dirty_text; i++) next_dest_line(r, false);
}

static index_type
reusable_history_lines(HistoryBuf *hb) {
    // count of oldest lines that rewrap to themselves at the same width
    index_type xnum = hb->xnum, ans = 0;
    bool prev_wrapped = false, prev_full = false;
    Line l = {.xnum = xnum, .text_cache = hb->text_cache};
    for (index_type y = 0; y + 1 < hb->count; y++) {
        historybuf_init_line(hb, hb->count - y - 1, &l);
        CPUCell *c = l.cpu_cells;
        const index_type limit = rewrap_line_width(c, xnum);
        if (prev_wrapped && (!prev_full || !limit)) return ans;
        if (limit && c[limit - 1].is_multicell && c[limit - 1].x != mcd_x_limit(c + limit - 1) - 1) return ans;
        for (index_type x = 0; x < limit; x++)
            if (c[x].is_multicell && c[x].scale > 1) return ans;
        prev_wrapped = c[xnum - 1].next_char_was_wrapped;
        prev_full = limit == xnum;
        if (!prev_wrapped) ans = y + 1;
    }
    return ans;
}

static void
clear_trailing_blanks(HistoryBuf *hb, index_type count) {
    Line l = {.xnum = hb->xnum, .text_cache = hb->text_cache};
    for (index_type y = 0; y < count; y++) {
        historybuf_init_line(hb, hb->count - y - 1, &l);
        const index_type limit = rewrap_line_width(l.cpu_cells, l.xnum);
        zero_at_ptr_count(l.cpu_cells + limit, l.xnum - limit);
    }
}

static void
apply_tracked_image_positions(const Rewrap *r, index_type old_history_count) {
    if (!r->num_image_positions) return;
    // num_pushed gives the absolute row number of live screen row zero,
    // including rows that fell out of scrollback during rewrap.
    const int64_t screen_top = (int64_t)r->dest.hb->num_pushed;
    const int64_t content_rows = r->dest_line_from_linebuf ? (int64_t)r->dest.y + 1 : 0;
    for (size_t i = 0; i < r->num_image_positions; i++) {
        const TrackImagePosition *p = r->image_positions + i;
        int64_t row, column = p->original_column;
        if (p->dest_row >= 0) {
            row = p->dest_row - screen_top;
            column = p->dest_column + p->dest_column_offset;
        } else if (p->source_row >= r->num_content_lines_before) {
            // Keep the same gap between the content and the image below it.
            row = content_rows + p->source_row - r->num_content_lines_before;
        } else {
            // Reused history keeps its row numbers, so an image above the
            // oldest retained row keeps its distance from it.
            row = p->source_row + old_history_count - screen_top;
        }
        *p->column = image_coordinate(column);
        *p->row = image_coordinate(row + p->row_offset);
        *p->column_offset = p->dest_column_offset;
        *p->anchor_kind = p->dest_anchor_kind;
        const CPUCell *cells = cells_for_image_anchor(r->dest.lb, r->dest.hb, row);
        if (cells && column >= 0 && column < rewrap_line_width(cells, dest_xnum)) *p->anchor_kind |= IMAGE_ANCHOR_ORIGIN_IN_SPAN;
    }
}

ResizeResult
resize_screen_buffers(
    LineBuf *lb, HistoryBuf *hb, HistoryResizeMode hb_mode, index_type lines, index_type columns, ANSIBuf *as_ansi_buf, TrackCursor *cursors,
    TrackImagePosition *image_positions, size_t num_image_positions) {
    ResizeResult ans = {0};
    ans.lb = alloc_linebuf(lines, columns, lb->text_cache);
    if (!ans.lb) return ans;
    ans.lb->bidi_stamped = lb->bidi_stamped;
    RAII_PyObject(raii_nlb, (PyObject *)ans.lb);
    (void)raii_nlb;
    // sb holds the rows below the first row of multiline chars
    static_assert((SCALE_BITS << 1) >= (1u << SCALE_BITS) - 2u, "sb is too small for the tallest multiline char");
    LineBuf *sb = alloc_linebuf(SCALE_BITS << 1, columns, lb->text_cache);
    if (!sb) return ans;
    RAII_PyObject(scratch, (PyObject *)sb);
    (void)scratch;
    HistoryBuf *src_hb = hb;
    const index_type old_history_count = hb ? hb->count : 0;
    index_type reused = 0;
    RAII_PyObject(raii_tail, NULL);
    if (hb) {
        if (hb_mode == HISTORY_CONSUME && columns == lb->xnum && lines != lb->ynum) reused = reusable_history_lines(hb);
        // copying a long tail would cost more than a plain rewrap
        if (reused < hb->count - reused) reused = 0;
        if (reused) {
            src_hb = alloc_historybuf(hb->count - reused, columns, 0, hb->text_cache);
            if (!src_hb) return ans;
            raii_tail = (PyObject *)src_hb;
            Line l = {.xnum = columns, .text_cache = hb->text_cache};
            for (index_type y = reused; y < hb->count; y++) {
                historybuf_init_line(hb, hb->count - y - 1, &l);
                historybuf_add_line(src_hb, &l, as_ansi_buf);
                historybuf_note_bidi(src_hb, l.attrs);
            }
        }
        ans.hb = historybuf_alloc_for_rewrap(columns, hb);
        if (!ans.hb) return ans;
    }
    // Nothing below this point may fail, as hb is modified and, with
    // HISTORY_CONSUME, its storage is moved into ans.hb, both here and in the
    // fast path of rewrap(). All allocations must be done above.
    if (reused) {
        clear_trailing_blanks(hb, reused);
        historybuf_fast_rewrap(ans.hb, hb, reused, true);
    }
    RAII_PyObject(raii_nhb, (PyObject *)ans.hb);
    (void)raii_nhb;
    Rewrap r = {
        .src = {.lb = lb, .hb = src_hb},
        .dest = {.lb = ans.lb, .hb = ans.hb, .y = reused},
        .as_ansi_buf = as_ansi_buf,
        .cursors = cursors,
        .image_positions = image_positions,
        .num_image_positions = num_image_positions,
        .sb = sb,
        .consume_src_hb = hb_mode != HISTORY_PRESERVE,
    };
    for (TrackCursor *t = cursors; !t->is_sentinel; t++) {
        t->dest_x = t->x;
        t->dest_y = t->y;
        t->placed = false;
        t->pending_wrap = t->x >= lb->xnum;
    }
    rewrap(&r);
    apply_tracked_image_positions(&r, old_history_count);
    ans.num_content_lines_before = r.num_content_lines_before;
    ans.num_content_lines_after = MIN(r.dest.y + 1, ans.lb->ynum);
    if (hb) historybuf_finish_rewrap(ans.hb, hb);
    for (unsigned i = 0; i < ans.num_content_lines_after; i++) linebuf_mark_line_dirty(ans.lb, i);
    for (TrackCursor *t = cursors; !t->is_sentinel; t++) {
        t->dest_x = MIN(t->dest_x, columns);
        t->dest_y = MIN(t->dest_y, lines);
    }
    Py_INCREF(raii_nlb);
    Py_XINCREF(raii_nhb);
    ans.ok = true;
    return ans;
}

static void
nuke_in_line(CPUCell *cp, index_type start, index_type x_limit) {
    for (index_type x = start; x < x_limit; x++) {
        cell_set_char(cp + x, 0);
        cell_clear_multicell(cp + x);
    }
}

static void
nuke_multicell_char_at(LineBuf *lb, index_type x_, index_type y_) {
    CPUCell *cp;
    linebuf_init_cells(lb, y_, &cp, NULL);
    const CPUCell ref = cp[x_];
    // only the adjacent rows that continue the char, as it may be partial or torn
    index_type y_start = y_, y_limit = y_ + 1;
    while (y_start > 0 && y_ - y_start < ref.y && continues_multicell_char(linebuf_cpu_cells_for_line(lb, y_start - 1) + x_, &ref, ref.y - (y_ - y_start) - 1))
        y_start--;
    while (y_limit < lb->ynum && y_limit - y_ + ref.y < ref.scale &&
           continues_multicell_char(linebuf_cpu_cells_for_line(lb, y_limit) + x_, &ref, ref.y + (y_limit - y_)))
        y_limit++;
    while (cp[x_].x && x_ > 0) x_--;
    index_type x_limit = MIN(lb->xnum, x_ + mcd_x_limit(&cp[x_]));
    for (index_type y = y_start; y < y_limit; y++) {
        linebuf_init_cells(lb, y, &cp, NULL);
        nuke_in_line(cp, x_, x_limit);
        linebuf_mark_line_dirty(lb, y);
    }
}


ResizeResult
resize_screen_buffer_without_rewrap(LineBuf *lb, index_type lines, index_type columns, TrackCursor *cursors) {
    ResizeResult ans = {0};
    ans.lb = alloc_linebuf(lines, columns, lb->text_cache);
    if (!ans.lb) return ans;
    ans.lb->bidi_stamped = lb->bidi_stamped;
    Rewrap r = {
        .src = {.lb = lb},
        .cursors = cursors,
    };
    exclude_empty_lines_at_bottom(&r);
    ans.num_content_lines_before = r.num_content_lines_before;
    ans.num_content_lines_after = MIN(lines, r.num_content_lines_before);

    index_type xcommon = MIN(lb->xnum, ans.lb->xnum);
    for (index_type y = 0; y < ans.num_content_lines_after; y++) {
        linebuf_init_line(lb, y);
        linebuf_init_line(ans.lb, y);
        ans.lb->line_attrs[y] = lb->line_attrs[y];
        ans.lb->line_attrs[y].has_dirty_text = true;
        memcpy(ans.lb->line->cpu_cells, lb->line->cpu_cells, xcommon * sizeof(lb->line->cpu_cells[0]));
        memcpy(ans.lb->line->render_cells, lb->line->render_cells, xcommon * sizeof(lb->line->render_cells[0]));
        if (xcommon > lb->line->xnum) {
            // extend the colors/styles of the last cell to edge
            const uint32_t style_idx = lb->line->cpu_cells[xcommon - 1].style_idx;
            for (index_type x = xcommon; x < ans.lb->line->xnum; x++) ans.lb->line->cpu_cells[x].style_idx = style_idx;
        } else if (xcommon < lb->line->xnum) {
            // remove multicell chars that were split at the right edge
            index_type last_x = xcommon - 1;
            CPUCell *c = ans.lb->line->cpu_cells + last_x;
            if (c->is_multicell && c->x + 1u < mcd_x_limit(c)) {
                while (ans.lb->line->cpu_cells[last_x].x && last_x > 0) last_x--;
                nuke_in_line(ans.lb->line->cpu_cells, last_x, ans.lb->line->xnum);
            }
        }
    }
    // Fill new empty lines at the bottom with the most common background color
    // from the existing content, so expanding the screen looks visually smooth
    // without flashing app-specific colors (e.g. a statusline at the last row).
    if (ans.num_content_lines_before < lines) {
        uint32_t fill_bg = 0;
        bg_freq_map freq;
        vt_init(&freq);
        const CellStyleTable *t = tc_style_table(lb->text_cache);
        for (index_type y = 0; y < ans.num_content_lines_after; y++) {
            CPUCell *cp;
            linebuf_init_cells(lb, y, &cp, NULL);
            for (index_type x = 0; x < lb->xnum; x++) {
                bg_freq_map_itr itr = vt_get_or_insert(&freq, style_table_get(t, cp[x].style_idx)->bg, 0);
                if (!vt_is_end(itr)) itr.data->val++;
            }
        }
        uint32_t best_count = 0;
        vt_create_for_loop(bg_freq_map_itr, itr, &freq) {
            if (itr.data->val > best_count) {
                best_count = itr.data->val;
                fill_bg = itr.data->key;
            }
        }
        vt_cleanup(&freq);
        if (fill_bg) {
            CellStyleTable *t = tc_style_table(ans.lb->text_cache);
            uint32_t style_cache = 0;
            for (index_type y = ans.num_content_lines_after; y < ans.lb->ynum; y++) {
                linebuf_init_line(ans.lb, y);
                for (index_type x = 0; x < ans.lb->xnum; x++) {
                    CellStyle st = *style_table_get(t, ans.lb->line->cpu_cells[x].style_idx);
                    st.bg = fill_bg;
                    ans.lb->line->cpu_cells[x].style_idx = style_table_intern_cached(t, &st, &style_cache);
                }
            }
        }
    }
    if (ans.num_content_lines_after && (ans.num_content_lines_after < ans.num_content_lines_before || ans.num_content_lines_after < lines)) {
        // delete multicell chars split at the bottom, and chars that were cut
        // off at the bottom of the screen but no longer are, as there are now
        // lines below them
        linebuf_init_line(ans.lb, ans.num_content_lines_after - 1);
        for (index_type x = 0; x < ans.lb->xnum; x++) {
            CPUCell *c = ans.lb->line->cpu_cells + x;
            if (c->is_multicell && c->y < c->scale - 1) nuke_multicell_char_at(ans.lb, x, ans.num_content_lines_after - 1);
        }
    }
    for (TrackCursor *tc = cursors; !tc->is_sentinel; tc++) {
        // waiting to wrap before, or just past the last cell after the resize
        tc->pending_wrap = tc->x >= lb->xnum || tc->x == ans.lb->xnum;
        tc->dest_x = MIN(tc->x, ans.lb->xnum - 1);
        tc->dest_y = MIN(tc->y, ans.lb->ynum - 1);
    }
    ans.ok = true;
    return ans;
}
