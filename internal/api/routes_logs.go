package api

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strings"
	"time"

	"aistudioapi/internal/logging"
)

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/logs")
	switch {
	case path == "" || path == "/":
		if r.Method == http.MethodDelete {
			query := parseOperationalQuery(r)
			withCursor := query.boolean("with_cursor")
			if !s.validOperationalQuery(w, query) {
				return
			}
			removed, cursor := logging.ClearWithCursor()
			resp := map[string]any{
				"ok":       true,
				"removed":  removed,
				"total":    cursor.Size,
				"capacity": cursor.Capacity,
			}
			if withCursor {
				resp["ring_id"] = cursor.ID
				resp["cleared_through"] = cursor.ClearedThrough
				resp["ring_seq"] = cursor.Seq
			}
			s.writeJSON(w, 200, resp)
			return
		}
		if r.Method != http.MethodGet {
			s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
			return
		}
		query := parseOperationalQuery(r)
		withCursor := query.boolean("with_cursor")
		limit := min(1000, max(1, query.intRange("limit", 300, math.MinInt, math.MaxInt)))
		if !s.validOperationalQuery(w, query) {
			return
		}
		level := cleanRuntimeLogLevel(query.text("level", 0))
		category := query.text("category", 0)
		if strings.TrimSpace(category) == "" {
			category = "model"
		}
		entries, cursor := logging.RecentSnapshot(
			level, limit,
			query.text("search", 0),
			query.text("order", 0),
			category,
			query.text("request_id", 0),
			query.text("model", 0),
			query.text("account_id", 0),
		)
		if !withCursor {
			omitLogPositions(entries)
		}
		resp := map[string]any{
			"ok":       true,
			"count":    len(entries),
			"total":    cursor.Size,
			"capacity": cursor.Capacity,
			"logs":     entries,
		}
		if withCursor {
			resp["ring_id"] = cursor.ID
			resp["ring_seq"] = cursor.Seq
		}
		s.writeReportJSON(w, r, resp)
	case path == "/stream-ticket":
		if r.Method != http.MethodPost {
			s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
			return
		}
		s.writeJSON(w, 200, map[string]any{"ok": true, "ticket": s.newStreamTicket()})
	case path == "/history":
		if r.Method != http.MethodGet {
			s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
			return
		}
		query := parseOperationalQuery(r)
		level := query.text("level", 0)
		if level == "" {
			level = "INFO"
		}
		page := query.intRange("page", 1, 1, math.MaxInt)
		pageSize := query.intRange("page_size", 100, 1, 500)
		search := query.text("search", 256)
		itemsOnly := query.boolean("items_only")
		withRunning := query.boolean("with_running")
		withPositions := query.boolean("with_positions")
		if !s.validOperationalQuery(w, query) {
			return
		}
		category := query.text("category", 0)
		if strings.TrimSpace(category) == "" {
			category = "model"
		}
		reqID := query.text("request_id", 0)
		// Sample before pinning the log page: the request may finish during
		// the scan. Do not read SQLite or hold a history lock while scanning.
		sampledRunning := withRunning && reqID != "" && s.History != nil && s.History.IsActive(reqID)
		result, err := logging.QueryArchivePageWithPositions(
			r.Context(),
			level,
			search,
			query.text("order", 0),
			category,
			reqID,
			query.text("model", 0),
			query.text("account_id", 0),
			page, pageSize, withPositions,
		)
		if err != nil {
			switch {
			case errors.Is(err, context.DeadlineExceeded):
				s.writeJSON(w, http.StatusGatewayTimeout, map[string]any{"detail": "读取归档日志超时"})
			case !errors.Is(err, context.Canceled):
				s.writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": "无法读取归档日志"})
			}
			return
		}
		slice := result.Entries
		if slice == nil {
			slice = []logging.Entry{}
		}
		resp := map[string]any{
			"ok":              true,
			"items":           slice,
			"count":           len(slice),
			"total":           result.Total,
			"capacity":        result.Capacity,
			"page":            page,
			"page_size":       pageSize,
			"total_truncated": false,
			"source":          result.Source,
			"dropped":         result.Dropped,
		}
		if withRunning || withPositions {
			w.Header().Set("Cache-Control", "no-store")
		}
		if sampledRunning {
			resp["sampled_running"] = true
		}
		if result.Positions != nil {
			resp["positions"] = result.Positions
		}
		if result.Partial {
			resp["partial"] = true
		}
		if !itemsOnly {
			resp["logs"] = slice // Legacy alias; the console already reads items.
		}
		s.writeReportJSON(w, r, resp)
	case path == "/stream":
		if r.Method != http.MethodGet {
			s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
			return
		}
		s.handleLogStream(w, r)
	default:
		s.writeJSON(w, 404, map[string]any{"detail": "Not found"})
	}
}

func cleanRuntimeLogLevel(raw string) string {
	switch level := strings.ToUpper(strings.TrimSpace(raw)); level {
	case "DEBUG", "INFO", "WARNING", "ERROR", "CRITICAL":
		return level
	default:
		return "INFO"
	}
}

func omitLogPositions(entries []logging.Entry) {
	for i := range entries {
		entries[i].RingSeq = 0
	}
}

func logStreamStats(size, capacity int, seq int64, withCursor bool) map[string]any {
	frame := map[string]any{"ok": true, "total": size, "capacity": capacity}
	if withCursor {
		frame["ring_seq"] = seq
	}
	return frame
}

func (s *Server) handleLogStream(w http.ResponseWriter, r *http.Request) {
	query := parseOperationalQuery(r)
	withCursor := query.boolean("with_cursor")
	snapshotPositions := query.boolean("snapshot_positions")
	limit := min(500, max(1, query.intRange("limit", 300, math.MinInt, math.MaxInt)))
	if !s.validOperationalQuery(w, query) {
		return
	}
	level := cleanRuntimeLogLevel(query.text("level", 0))
	search := query.text("search", 0)
	category := query.text("category", 0)
	if strings.TrimSpace(category) == "" {
		category = "model"
	}
	reqID := query.text("request_id", 0)
	model := query.text("model", 0)
	accountID := query.text("account_id", 0)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)

	sendTimeout := s.streamSendTimeout()
	if sendTimeout <= 0 {
		sendTimeout = 15 * time.Second
	}
	deadline, stop := watchWriteDeadline(s.lifetime, w, sendTimeout)
	defer stop()
	sw := &sseWriter{w: w, managedDeadline: deadline}

	// Frontend LogsView expects snapshot logs in ascending chronological order.
	entries, cursor := logging.RecentSnapshot(level, limit, search, "asc", category, reqID, model, accountID)
	ready := logStreamStats(cursor.Size, cursor.Capacity, cursor.Seq, withCursor)
	ready["level"] = level
	if withCursor {
		ready["ring_id"] = cursor.ID
	}
	if err := sw.event("ready", ready); err != nil {
		return
	}
	// Keep the original watermark-only snapshot unless the client also
	// requests stable row positions across reconnects.
	if !withCursor || !snapshotPositions {
		omitLogPositions(entries)
	}
	snapshot := map[string]any{"count": len(entries), "logs": entries}
	if withCursor {
		snapshot["ring_seq"] = cursor.Seq
	}
	if err := sw.event("snapshot", snapshot); err != nil {
		return
	}
	// Coalesce only entries already returned by this poll. Control frames
	// still flush immediately, and each log keeps its own EventSource event.
	batch := logBatch{stream: sw}
	enc := json.NewEncoder(&batch)
	enc.SetEscapeHTML(false)
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-s.lifetime.Done():
			return
		case <-r.Context().Done():
			return
		case <-ticker.C:
			latest, next := logging.QuerySinceSeq(cursor.Seq, level, search, category, reqID, model, accountID)
			if withCursor && sendLogCursorChanges(sw, cursor, next) != nil {
				return
			}
			cursor = next
			for i := range latest {
				if !withCursor {
					latest[i].RingSeq = 0
				}
				if err := enc.Encode(&latest[i]); err != nil {
					// Preserve valid predecessors if a metadata value is not JSON.
					_ = batch.flush()
					return
				}
			}
			if err := batch.flush(); err != nil {
				return
			}
		case <-ping.C:
			_, seq, size, capacity := logging.RingState()
			if err := sw.event("ping", logStreamStats(size, capacity, seq, withCursor)); err != nil {
				return
			}
		}
	}
}

// Base both notices on the poll's unfiltered snapshot. A jump between
// matching rows (or in a heartbeat) says nothing about lost records.
func sendLogCursorChanges(sw *sseWriter, previous, current logging.RingCursor) error {
	if current.ClearedThrough > previous.ClearedThrough {
		if err := sw.event("clear", map[string]any{
			"ring_id":         current.ID,
			"cleared_through": current.ClearedThrough,
			"ring_seq":        current.Seq,
			"total":           current.Size,
			"capacity":        current.Capacity,
		}); err != nil {
			return err
		}
	}
	// Everything through this position has left the ring. Ignore records
	// already polled or deliberately cleared, even if the ring wrapped again.
	through := current.Seq - int64(current.Size)
	after := max(previous.Seq, current.ClearedThrough)
	if through <= after {
		return nil
	}
	return sw.event("gap", map[string]any{
		"ring_id":     current.ID,
		"from_seq":    after + 1,
		"through_seq": through,
		"ring_seq":    current.Seq,
		"total":       current.Size,
		"capacity":    current.Capacity,
	})
}

// json.Encoder writes one newline-terminated JSON value at a time. Keep
// whole SSE events together and bypass the batch for oversized metadata.
type logBatch struct {
	stream *sseWriter
	buf    []byte
}

func (b *logBatch) Write(line []byte) (int, error) {
	const prefix = "event: log\ndata: "
	const limit = 4 << 10
	size := len(prefix) + len(line) + 1
	if len(b.buf)+size > limit {
		if err := b.flush(); err != nil {
			return 0, err
		}
		if size > limit {
			if err := b.stream.writeFrame(unknownSSEFrame, []byte(prefix), line, []byte("\n")); err != nil {
				return 0, err
			}
			return len(line), nil
		}
	}
	if b.buf == nil {
		b.buf = make([]byte, 0, limit)
	}
	b.buf = append(b.buf, prefix...)
	b.buf = append(b.buf, line...)
	b.buf = append(b.buf, '\n')
	return len(line), nil
}

func (b *logBatch) flush() error {
	if len(b.buf) == 0 {
		return nil
	}
	err := b.stream.writeBytes(b.buf)
	b.buf = b.buf[:0]
	return err
}
