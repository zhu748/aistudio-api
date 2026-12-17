package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"aistudioapi/internal/config"
	"aistudioapi/internal/history"
	"aistudioapi/internal/logging"
	"aistudioapi/internal/requestctx"
)

func TestActiveRowsUseFinishedOrderOnTies(t *testing.T) {
	s, _ := newTestServer(t, "dashboard")
	for i := range 12 {
		s.History.Begin(history.Record{RequestID: fmt.Sprintf("req_%02d", i), StartedAt: float64(1 + i%2), Result: "running"})
	}
	h := s.Handler()
	for _, q := range []string{"", "?summary=true"} {
		req := httptest.NewRequest(http.MethodGet, "/api/requests/active"+q, nil)
		req.Header.Set("Authorization", "Bearer dashboard")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		var rows struct{ Items []history.Record }
		if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil || w.Code != 200 || len(rows.Items) != 12 {
			t.Fatalf("active%s: status=%d, size=%d, err=%v", q, w.Code, len(rows.Items), err)
		}
		for i, suffix := range []int{11, 9, 7, 5, 3, 1, 10, 8, 6, 4, 2, 0} {
			row := rows.Items[i]
			if want := fmt.Sprintf("req_%02d", suffix); row.RequestID != want {
				t.Errorf("active%s: row %d = %s; want %s", q, i, row.RequestID, want)
				break
			}
		}
	}
}

func TestRequestListEmptyEnvelopes(t *testing.T) {
	s, _ := newTestServer(t, "dashboard")
	defer s.StartShutdown()
	h := s.Handler()
	for _, query := range []string{"summary=true", "summary=false"} {
		for path, want := range map[string]string{
			"/api/requests/active?":             `{"items":[],"total":0}`,
			"/api/requests?page=3&page_size=7&": `{"items":[],"page":3,"page_size":7,"total":0}`,
		} {
			w := historyV2Request(h, path+query, "dashboard")
			if w.Code != http.StatusOK || w.Body.String() != want+"\n" {
				t.Fatalf("%s%s: %d %s", path, query, w.Code, w.Body)
			}
		}
	}
}

// Compare the public summary response to the projection of the full live row.
// Fix elapsed time so the two independent reads must agree exactly.
func TestActiveSummaryMatchesLiveDetail(t *testing.T) {
	s, _ := newTestServer(t, "dashboard")
	for i := range 3 {
		r := history.Record{RequestID: fmt.Sprintf("req_%d", i), StartedAt: float64(1 + i), Model: "initial",
			Stage: "received", Result: "running", KeyID: "key", IsStream: i == 1, ElapsedMs: new(12.0),
			Attempts: []history.Attempt{{}}, Usage: map[string]any{"total_tokens": 17}}
		s.History.Begin(r)
		if i == 0 {
			continue
		}
		tracker := requestctx.NewTracker(time.Now())
		s.activeTrackers[r.RequestID] = requestObservation{tracker: tracker}
		if i == 1 {
			continue
		}
		tracker.SetModel("resolved", "requested")
		tracker.SetAccount("account", "示例", "fixture")
		tracker.SetUsage(map[string]any{"total_tokens": 0})
		tracker.MarkFirstByte()
		ctx := requestctx.WithTracker(t.Context(), tracker)
		requestctx.EndAttempt(ctx, time.Millisecond, 0, "")
		requestctx.BeginUpstream(ctx)
		requestctx.RecordEvent(ctx, "answering", "fixture")
	}
	h := s.Handler()
	read := func(query string) []byte {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/requests/active"+query, nil)
		req.Header.Set("Authorization", "Bearer dashboard")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("status=%d, cache=%q", w.Code, w.Header().Get("Cache-Control"))
		}
		return w.Body.Bytes()
	}
	var detail struct{ Items []history.Record }
	if err := json.Unmarshal(read(""), &detail); err != nil || len(detail.Items) != 3 {
		t.Fatalf("active details: %v, %d", err, len(detail.Items))
	}
	var items []any
	for _, rec := range detail.Items {
		items = append(items, rec.Summary())
	}
	want, err := json.Marshal(map[string]any{"items": items, "total": 3})
	if err != nil {
		t.Fatal(err)
	}
	got := read("?summary=true")
	if string(got) != string(want)+"\n" {
		t.Fatalf("active summary: %s want %s", got, want)
	}
	// In descending order: live zero, live unknown, no tracker.
	var rows struct{ Items []history.RequestSummary }
	if err := json.Unmarshal(got, &rows); err != nil || len(rows.Items) != 3 {
		t.Fatalf("active counters: %v, %s", err, got)
	}
	for i, want := range []struct {
		attempts int
		tokens   any
	}{{2, float64(0)}, {0, nil}, {1, float64(17)}} {
		row := rows.Items[i]
		if row.AttemptCount != want.attempts || row.TotalTokens != want.tokens {
			t.Errorf("%s: attempts=%d, tokens=%v", row.RequestID, row.AttemptCount, row.TotalTokens)
		}
	}
}

func BenchmarkActiveSummary(b *testing.B) {
	b.Setenv("AISTUDIO_CONFIG_FILE", "../config/defaults.yaml")
	b.Cleanup(config.Invalidate)
	level := logging.Level()
	logging.SetLevel("ERROR")
	b.Cleanup(func() { logging.SetLevel(level) })
	for _, n := range []int{0, 1, 32} {
		b.Run(fmt.Sprintf("rows%d", n), func(b *testing.B) {
			hist := history.New("", false, 7, 1000)
			b.Cleanup(hist.Close)
			s := NewServer(&config.Settings{DataDir: b.TempDir(), WebPassword: "dashboard"}, nil, nil, nil, nil, nil, nil, nil, nil, hist)
			b.Cleanup(s.StartShutdown)
			for i := range n {
				id := fmt.Sprintf("req_%02d", i)
				hist.Begin(history.Record{RequestID: id, StartedAt: float64(i + 1), Protocol: "openai", Result: "running", IsStream: true})
				tracker := requestctx.NewTracker(time.Now())
				tracker.SetModel("resolved", "requested")
				tracker.SetAccount("account", "示例", "")
				tracker.MarkFirstByte()
				ctx := requestctx.WithTracker(b.Context(), tracker)
				requestctx.RecordRequestedParameters(ctx, map[string]any{"temperature": 0.7})
				requestctx.SetEffectiveParameters(ctx, map[string]any{"temperature": 0.5})
				for range 8 {
					requestctx.RecordEvent(ctx, "running", "fixture")
				}
				requestctx.BeginUpstream(ctx)
				s.activeTrackers[id] = requestObservation{tracker: tracker}
			}
			h := s.Handler()
			b.ReportAllocs()
			for b.Loop() {
				req := httptest.NewRequest(http.MethodGet, "/api/requests/active?summary=true", nil)
				req.Header.Set("Authorization", "Bearer dashboard")
				w := httptest.NewRecorder()
				h.ServeHTTP(w, req)
				if w.Code != 200 || w.Body.Len() == 0 {
					b.Fatal(w.Code)
				}
			}
		})
	}
}
