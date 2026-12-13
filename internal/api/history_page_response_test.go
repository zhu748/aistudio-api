package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aistudioapi/internal/config"
	"aistudioapi/internal/history"
)

func TestCapturedPageMatchesHistoryResponse(t *testing.T) {
	s, _ := newTestServer(t, "dashboard")
	defer s.StartShutdown()
	now := float64(time.Now().Unix())
	for i := range 16 {
		rec := history.Record{
			RequestID: fmt.Sprintf("req_%d", i), StartedAt: now - float64(i),
			Result: "success", StatusCode: 200, Model: "示例<&>",
			ClientHeaders: [][2]string{{"Authorization", "secret-fixture"}},
		}
		switch i {
		case 9, 12:
			rec.Payload = json.RawMessage(`{"n":9007199254740993, "pad":"` + strings.Repeat("x", 128<<10) + `"}`)
		case 11:
			rec.ClientBody = strings.Repeat("中文 &\n", 4096)
		}
		s.History.Finish(rec)
	}
	h := s.Handler()
	for _, page := range []int{1, 2, 3} {
		items, total, err := s.History.QueryPage(t.Context(), page, 8, history.QueryFilters{})
		if err != nil || total != 16 || page <= 2 && len(items) != 8 {
			t.Fatalf("page %d: got %d/%d: %v", page, len(items), total, err)
		}
		var want bytes.Buffer
		enc := json.NewEncoder(&want)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(map[string]any{"items": items, "total": total, "page": page, "page_size": 8}); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/requests?page=%d&page_size=8", page), nil)
		req.Header.Set("Authorization", "Bearer dashboard")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != 200 || w.Header().Get("Content-Type") != "application/json" || !bytes.Equal(w.Body.Bytes(), want.Bytes()) || bytes.Contains(w.Body.Bytes(), []byte("secret-fixture")) {
			t.Fatalf("page %d: status=%d, got %d bytes, want %d", page, w.Code, w.Body.Len(), want.Len())
		}
	}
}

// Count the gateway's allocations, including SQLite, decoding and the JSON
// response, without retaining an extra copy in the test's HTTP recorder.
func BenchmarkHistoryPageResponse(b *testing.B) {
	const count = 32
	for _, n := range []int{0, 32 << 10, 240 << 10} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			dir := b.TempDir()
			hist := history.New(filepath.Join(dir, "requests.sqlite3"), true, 7, count)
			b.Cleanup(hist.Close)
			s := NewServer(&config.Settings{DataDir: dir}, nil, nil, nil, nil, nil, nil, nil, nil, hist)
			b.Cleanup(s.StartShutdown)
			now := float64(time.Now().Unix())
			for i := range count {
				rec := history.Record{RequestID: fmt.Sprintf("req_%02d", i), StartedAt: now - float64(i), Result: "success", StatusCode: 200, Model: "example"}
				if n > 0 {
					rec.Payload = json.RawMessage(`{"text":"` + strings.Repeat("x", n) + `"}`)
				}
				hist.Finish(rec)
			}
			req := httptest.NewRequest(http.MethodGet, "/api/requests?page_size=32", nil)
			b.ReportAllocs()
			for b.Loop() {
				w := httptest.NewRecorder()
				w.Body = nil
				s.handleRequests(w, req)
				if w.Code != 200 {
					b.Fatal(w.Code)
				}
			}
		})
	}
}
