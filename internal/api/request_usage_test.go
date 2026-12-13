package api

import (
	"encoding/json"
	"testing"
	"time"

	"aistudioapi/internal/history"
	"aistudioapi/internal/requestctx"
)

func TestRequestUsageTotalsAcrossHistoryViews(t *testing.T) {
	s, _ := newTestServer(t, "dashboard")
	now := time.Now()
	type sample struct {
		usage map[string]any
		total any // JSON number or null
	}
	cases := map[string]sample{
		"req_prompt":     {map[string]any{"prompt_tokens": 17, "cached_tokens": 7}, 17.0},
		"req_completion": {map[string]any{"completion_tokens": 5, "completion_tokens_details": map[string]any{"reasoning_tokens": 3}}, 5.0},
		"req_reported":   {map[string]any{"prompt_tokens": 8, "completion_tokens": 3, "total_tokens": 15}, 15.0},
		"req_zero":       {map[string]any{"prompt_tokens": 8, "completion_tokens": 3, "total_tokens": 0}, 11.0},
		"req_known_zero": {map[string]any{"total_tokens": 0}, 0.0},
		"req_unknown":    {},
		"req_half":       {map[string]any{"prompt_tokens": "9", "completion_tokens": 7}, 7.0},
		"req_invalid":    {map[string]any{"prompt_tokens": -1, "completion_tokens": 3.5}, nil},
		"req_zero_input": {map[string]any{"prompt_tokens": 0}, 0.0},
		"req_details":    {map[string]any{"cached_tokens": 1, "reasoning_tokens": 3}, nil},
	}
	for id, test := range cases {
		row := history.Record{RequestID: id, StartedAt: float64(now.Unix()), Result: "running", Usage: test.usage}
		if id == "req_completion" {
			row.Usage = nil
			tracker := requestctx.NewTracker(now)
			tracker.SetUsage(test.usage)
			s.activeTrackers[id] = requestObservation{tracker: tracker}
		}
		s.History.Begin(row)
	}
	h := s.Handler()
	get := func(path string, dst any) {
		t.Helper()
		w := historyV2Request(h, "/api/requests"+path, "dashboard")
		if err := json.Unmarshal(w.Body.Bytes(), dst); w.Code != 200 || err != nil {
			t.Fatalf("GET %q: %d %v", path, w.Code, err)
		}
	}
	for _, path := range []string{"/active", ""} {
		var summaries struct{ Items []history.RequestSummary }
		var full struct{ Items []history.Record }
		get(path+"?summary=true", &summaries)
		get(path, &full)
		if len(summaries.Items) != len(cases) || len(full.Items) != len(cases) {
			t.Fatalf("%s: wrong page sizes", path)
		}
		for _, row := range summaries.Items {
			if want := cases[row.RequestID].total; row.TotalTokens != want {
				t.Errorf("%s summary %s: total = %v, want %v", path, row.RequestID, row.TotalTokens, want)
			}
		}
		for _, row := range full.Items {
			var detail history.Record
			get("/"+row.RequestID, &detail)
			if want := cases[row.RequestID].total; row.Usage["total_tokens"] != want || detail.Usage["total_tokens"] != want {
				t.Errorf("%s %s: list/detail = %v/%v, want %v", path, row.RequestID, row.Usage["total_tokens"], detail.Usage["total_tokens"], want)
			}
		}
		if path == "/active" {
			for id, test := range cases {
				s.History.Finish(history.Record{RequestID: id, StartedAt: float64(now.Unix()), Result: "success", Usage: test.usage})
			}
		}
	}
	// The read-only display must not change shared active maps or the exported record.
	var raw struct{ Items []history.Record }
	get("/export", &raw)
	if len(raw.Items) != len(cases) {
		t.Fatal("missing exported records")
	}
	for _, row := range raw.Items {
		if row.RequestID == "req_prompt" && row.Usage["total_tokens"] != nil || row.RequestID == "req_zero" && row.Usage["total_tokens"] != 0.0 {
			t.Errorf("export changed: %s %v", row.RequestID, row.Usage)
		}
	}
}
