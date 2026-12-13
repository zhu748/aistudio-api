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
	logging.Info("model", "before clear")
	w := &logFlushRecorder{ResponseRecorder: httptest.NewRecorder()}
	want := httptest.NewRecorder()
	w.onSnapshot = func() {
		logging.Clear()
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
		for _, entry := range logging.Snapshot() {
			if entry.RequestID == "batch-id" && entry.SigMeta["bad"] == nil {
				if err := single.event("log", entry); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, "GET", "/api/logs/stream?request_id=batch-id&with_cursor=1", nil)
	req.Header.Set("Authorization", "Bearer fixture")
	app.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK || len(w.frames) != 6 || !strings.HasPrefix(w.frames[2], "event: clear\n") {
		t.Fatalf("expected ready, snapshot, clear, two batches and a direct write; HTTP %d, %d flushes", w.Code, len(w.frames))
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
