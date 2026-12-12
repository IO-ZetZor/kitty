/*
 * resize.h
 * Copyright (C) 2024 Kovid Goyal <kovid at kovidgoyal.net>
 *
 * Distributed under terms of the GPL3 license.
 */

#pragma once
#include "line-buf.h"
#include "history.h"

typedef struct TrackCursor {
    index_type x, y;
    index_type dest_x, dest_y;
    // dest_x, dest_y have been set by the rewrap, so dest_y moves with the rows above it
    bool placed;
    // the cursor was one cell past the end of the content of its row and is
    // still there in dest, that is, it is waiting to wrap
    bool pending_wrap;
    bool preserve_blank_line;
    bool is_sentinel;
} TrackCursor;

enum {
    IMAGE_ANCHOR_CELL,
    IMAGE_ANCHOR_LINE_START,
    IMAGE_ANCHOR_BOUNDARY,
};

typedef struct TrackImagePosition {
    int32_t *column, *row, *column_offset;
    uint8_t *anchor_kind;
    int32_t row_offset, original_column, dest_column_offset;
    int64_t source_row, source_column;
    // Count rows from the start of the rewrapped history.
    // A destination row of -1 means the anchor is still unmapped.
    int64_t dest_column, dest_row;
    struct TrackImagePosition *next_boundary;
    uint8_t dest_anchor_kind;
} TrackImagePosition;

void prepare_image_positions_for_rewrap(LineBuf *lb, HistoryBuf *hb, TrackImagePosition *positions, size_t count);

typedef struct ResizeResult {
    LineBuf *lb;
    HistoryBuf *hb;
    bool ok;
    index_type num_content_lines_before, num_content_lines_after;
} ResizeResult;

typedef enum HistoryResizeMode {
    // hb is never modified
    HISTORY_PRESERVE,
    // on success the storage of hb may be moved into the result, leaving hb
    // empty, so hb must be discarded. On failure hb is left untouched.
    HISTORY_CONSUME,
    // as HISTORY_CONSUME but never reuse unchanged lines, used in tests
    HISTORY_CONSUME_NO_REUSE,
} HistoryResizeMode;

ResizeResult resize_screen_buffers(
    LineBuf *lb, HistoryBuf *hb, HistoryResizeMode hb_mode, index_type lines, index_type columns, ANSIBuf *as_ansi_buf, TrackCursor *cursors,
    TrackImagePosition *image_positions, size_t num_image_positions);
ResizeResult resize_screen_buffer_without_rewrap(LineBuf *lb, index_type lines, index_type columns, TrackCursor *cursors);
