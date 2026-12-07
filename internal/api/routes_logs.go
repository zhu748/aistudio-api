package api

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"aistudioapi/internal/logging"
)

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/logs")
	switch {
	case path == "" || path == "/":
		if r.Method == http.MethodDelete {
			removed, cursor := logging.ClearWithCursor()
			resp := map[string]any{
				"ok":       true,
				"removed":  removed,
				"total":    cursor.Size,
				"capacity": cursor.Capacity,
			}
			if queryBoolTrue(r, "with_cursor") {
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
		level := r.URL.Query().Get("level")
		if level == "" {
			level = "INFO"
		}
		category := r.URL.Query().Get("category")
		if strings.TrimSpace(category) == "" {
			category = "model"
		}
		limit := queryInt(r, "limit", 300, 1, 1000)
		entries, _, cursor := logging.QuerySnapshot(
			level, limit,
			r.URL.Query().Get("search"),
			r.URL.Query().Get("order"),
			category,
			r.URL.Query().Get("request_id"),
			r.URL.Query().Get("model"),
			r.URL.Query().Get("account_id"),
		)
		resp := map[string]any{
			"ok":       true,
			"count":    len(entries),
			"total":    cursor.Size,
			"capacity": cursor.Capacity,
			"logs":     entries,
		}
		if queryBoolTrue(r, "with_cursor") {
			resp["ring_id"] = cursor.ID
			resp["ring_seq"] = cursor.Seq
		}
		s.writeJSON(w, 200, resp)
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
		level := r.URL.Query().Get("level")
		if level == "" {
			level = "INFO"
		}
		page := queryInt(r, "page", 1, 1, 100000)
		pageSize := queryInt(r, "page_size", 100, 1, 500)
		category := r.URL.Query().Get("category")
		if strings.TrimSpace(category) == "" {
			category = "model"
		}
		slice, total, capacity, err := logging.QueryArchiveContext(
			r.Context(),
			level,
			r.URL.Query().Get("search"),
			r.URL.Query().Get("order"),
			category,
			r.URL.Query().Get("request_id"),
			r.URL.Query().Get("model"),
			r.URL.Query().Get("account_id"),
			page, pageSize,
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
		if slice == nil {
			slice = []logging.Entry{}
		}
		s.writeJSON(w, 200, map[string]any{
			"ok":              true,
			"items":           slice,
			"logs":            slice,
			"count":           len(slice),
			"total":           total,
			"capacity":        capacity,
			"page":            page,
			"page_size":       pageSize,
			"total_truncated": false,
			"dropped":         logging.ArchiveDropped(),
		})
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

func queryInt(r *http.Request, key string, def, lo, hi int) int {
	v := r.URL.Query().Get(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	if n < lo {
		return lo
	}
	if n > hi {
		return hi
	}
	return n
}

func queryFloat(r *http.Request, key string, def float64) float64 {
	if v := r.URL.Query().Get(key); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return f
		}
	}
	return def
}

func queryBoolTrue(r *http.Request, name string) bool {
	switch strings.ToLower(strings.TrimSpace(r.URL.Query().Get(name))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func (s *Server) handleLogStream(w http.ResponseWriter, r *http.Request) {
	level := r.URL.Query().Get("level")
	if level == "" {
		level = "INFO"
	}
	limit := queryInt(r, "limit", 300, 1, 500)
	search := r.URL.Query().Get("search")
	category := r.URL.Query().Get("category")
	if strings.TrimSpace(category) == "" {
		category = "model"
	}
	reqID := r.URL.Query().Get("request_id")
	model := r.URL.Query().Get("model")
	accountID := r.URL.Query().Get("account_id")

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)

	sendTimeout := s.streamSendTimeout()
	if sendTimeout <= 0 {
		sendTimeout = 15 * time.Second
	}
	sw := &sseWriter{w: w, sendTimeout: sendTimeout}

	// Frontend LogsView expects snapshot logs in ascending chronological order.
	entries, _, cursor := logging.QuerySnapshot(level, limit, search, "asc", category, reqID, model, accountID)
	if err := sw.event("ready", map[string]any{
		"ok":       true,
		"level":    level,
		"total":    cursor.Size,
		"capacity": cursor.Capacity,
		"ring_id":  cursor.ID,
		"ring_seq": cursor.Seq,
	}); err != nil {
		return
	}
	if err := sw.event("snapshot", map[string]any{
		"count":    len(entries),
		"logs":     entries,
		"ring_seq": cursor.Seq,
	}); err != nil {
		return
	}
	lastSeq, lastCleared := cursor.Seq, cursor.ClearedThrough
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-s.closing:
			return
		case <-r.Context().Done():
			return
		case <-ticker.C:
			latest, cursor := logging.QuerySinceSeq(lastSeq, level, search, category, reqID, model, accountID)
			if cursor.ClearedThrough > lastCleared {
				lastCleared = cursor.ClearedThrough
				if err := sw.event("clear", map[string]any{
					"ring_id":         cursor.ID,
					"cleared_through": cursor.ClearedThrough,
					"ring_seq":        cursor.Seq,
					"total":           cursor.Size,
					"capacity":        cursor.Capacity,
				}); err != nil {
					return
				}
			}
			lastSeq = cursor.Seq
			for _, e := range latest {
				if err := sw.event("log", e); err != nil {
					return
				}
			}
		case <-ping.C:
			curRingID, curSeq, size, capVal := logging.RingState()
			if err := sw.event("ping", map[string]any{
				"ok":       true,
				"total":    size,
				"capacity": capVal,
				"ring_id":  curRingID,
				"ring_seq": curSeq,
			}); err != nil {
				return
			}
		}
	}
}
