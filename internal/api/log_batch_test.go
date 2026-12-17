package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"aistudioapi/internal/logging"
)

type logFlushRecorder struct {
	*httptest.ResponseRecorder
	frames     []string
	onSnapshot func()
}

func (w *logFlushRecorder) Flush() {
	w.ResponseRecorder.Flush()
	frame := w.Body.String()
	w.Body.Reset()
	w.frames = append(w.frames, frame)
	if strings.HasPrefix(frame, "event: snapshot\n") {
		w.onSnapshot()
	}
}

func TestLogStreamFlushesCompleteEventsWithinAPoll(t *testing.T) {
	app, _ := newTestServer(t, "fixture")
	defer app.StartShutdown()
	defer logging.SetLevel(logging.Level())
	logging.SetLevel("INFO")
	defer logging.Clear()
	logging.HTTPRequest("INFO", "requests", "batch-id", false, "system before clear")
	logging.WithContext("INFO", "model", "batch-id", "", "", "model before clear")
	w := &logFlushRecorder{ResponseRecorder: httptest.NewRecorder()}
	want := httptest.NewRecorder()
	w.onSnapshot = func() {
		logging.Clear()
		logging.HTTPRequest("INFO", "requests", "batch-id", false, "system after clear")
		for i := range 6 {
			var meta map[string]any
			switch i {
			case 2:
				meta = map[string]any{"large": strings.Repeat("m", 32<<10)}
			case 5:
				// A failed encoding must not discard earlier valid records.
				meta = map[string]any{"bad": make(chan int)}
			}
			logging.WithMeta("INFO", "model", "batch-id", "", "", "", meta, "entry %d <>&\n新", i)
		}
		single := &sseWriter{w: want}
		entries, _ := logging.RecentSnapshot("ALL", 0, "", "asc", "", "", "", "")
		for _, entry := range entries {
			if entry.Category == "model" && entry.RequestID == "batch-id" && entry.SigMeta["bad"] == nil {
				if err := single.event("log", entry); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, "GET", "/api/logs/stream?request_id=batch-id&category=+&with_cursor=1", nil)
	req.Header.Set("Authorization", "Bearer fixture")
	app.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK || len(w.frames) != 6 || !strings.HasPrefix(w.frames[2], "event: clear\n") {
		t.Fatalf("expected ready, snapshot, clear, two batches and a direct write; HTTP %d, %d flushes", w.Code, len(w.frames))
	}
	// A blank category defaults to model rows both before and after the clear.
	_, data, _ := strings.Cut(w.frames[1], "data: ")
	var snapshot struct{ Logs []logging.Entry }
	if json.Unmarshal([]byte(data), &snapshot) != nil || len(snapshot.Logs) != 1 || snapshot.Logs[0].Message != "model before clear" {
		t.Fatal("snapshot did not apply the default model filter")
	}
	if got := strings.Join(w.frames[3:], ""); got != want.Body.String() || strings.Count(got, "event: log\n") != 5 {
		t.Fatal("batch changed event framing, ordering, escaping or cursor")
	}
}

func TestManagementAccessDoesNotPolluteModelLogs(t *testing.T) {
	app, _ := newTestServer(t, "fixture")
	defer app.StartShutdown()
	defer logging.SetLevel(logging.Level())
	logging.SetLevel("INFO")
	defer logging.Clear()
	h := app.Handler()
	for _, tc := range []struct {
		path, category string
	}{{"/api/requests", "system"}, {"/healthz", "system"}, {"/api/logs", "system"}, {"/v1/models", "model"}} {
		token := "fixture"
		if tc.category == "model" {
			token = "sk-test-key"
		}
		w := historyV2Request(h, tc.path, token)
		id := w.Header().Get("X-Request-ID")
		if w.Code != 200 || id == "" {
			t.Fatalf("%s HTTP %d, id=%q", tc.path, w.Code, id)
		}
		for _, endpoint := range []string{"/api/logs", "/api/logs/history"} {
			for _, category := range []string{"model", "system", "all"} {
				path := endpoint + "?request_id=" + id + "&category=" + category
				res := historyV2Request(h, path, "fixture")
				var data struct {
					Logs []logging.Entry `json:"logs"`
				}
				if err := json.Unmarshal(res.Body.Bytes(), &data); err != nil || res.Code != 200 {
					t.Fatalf("%s: %d %v", path, res.Code, err)
				}
				want := category == tc.category || category == "all"
				if len(data.Logs) == 0 && !want {
					continue
				}
				if !want || len(data.Logs) != 1 || data.Logs[0].Category != tc.category || data.Logs[0].RequestID != id || data.Logs[0].Name != "requests" {
					t.Fatalf("%s access on %s with category %s: %v", tc.path, endpoint, category, data.Logs)
				}
			}
		}
	}
}

func TestLogStreamCursorOverrunsExcludeClearsAndPolledRows(t *testing.T) {
	before := logging.RingCursor{ID: "fixture", Seq: 100, Size: 5, Capacity: 5, ClearedThrough: 80}
	for _, tc := range []struct {
		name        string
		seq, cut    int64
		size        int
		first, last int64
	}{
		{"idle", 100, 80, 5, 0, 0},
		{"exact capacity", 105, 80, 5, 0, 0},
		{"one overwritten", 106, 80, 5, 101, 101},
		{"multiple wraps", 114, 80, 5, 101, 109},
		{"cleared before poll", 114, 114, 0, 0, 0},
		{"clear then refill", 119, 114, 5, 0, 0},
		{"clear then overrun", 123, 114, 5, 115, 118},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := logging.RingCursor{ID: before.ID, Seq: tc.seq, Size: tc.size, Capacity: 5, ClearedThrough: tc.cut}
			w := httptest.NewRecorder()
			sw := &sseWriter{w: w}
			if err := sendLogCursorChanges(sw, before, next); err != nil {
				t.Fatal(err)
			}
			// Advancing the cursor must not resend either notice on an idle poll.
			if err := sendLogCursorChanges(sw, next, next); err != nil {
				t.Fatal(err)
			}
			body := w.Body.String()
			if tc.cut > before.ClearedThrough {
				frame, rest, ok := strings.Cut(body, "\n\n")
				if !ok || !strings.HasPrefix(frame, "event: clear\n") {
					t.Fatalf("missing leading clear: %q", body)
				}
				body = rest
			}
			if tc.first == 0 {
				if body != "" {
					t.Fatalf("unexpected notice: %q", body)
				}
				return
			}
			line, ok := strings.CutPrefix(body, "event: gap\ndata: ")
			var gap struct {
				Ring            string `json:"ring_id"`
				From            int64  `json:"from_seq"`
				Through         int64  `json:"through_seq"`
				Seq             int64  `json:"ring_seq"`
				Total, Capacity int
			}
			if !ok || json.Unmarshal([]byte(line), &gap) != nil || gap.Ring != before.ID ||
				gap.From != tc.first || gap.Through != tc.last || gap.Seq != tc.seq || gap.Total != tc.size || gap.Capacity != next.Capacity {
				t.Fatalf("wrong gap: %q", body)
			}
		})
	}
}
