package history

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func BenchmarkHistoryWithLargePayloads(b *testing.B) {
	const count = 2500
	store := newTestHistory(b, 7, count)
	now := float64(time.Now().Unix())
	tx, err := store.db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	defer tx.Rollback()
	raw := Record{
		Model: "gemini", Protocol: "openai", ElapsedMs: new(200.0),
		AccountName: "fixture account", Attempts: []Attempt{{StatusCode: 200}},
		Usage: map[string]any{"total_tokens": 25}, ClientBody: strings.Repeat("x", 32<<10),
	}.encodePayload()
	for i := range count {
		if _, err := tx.Exec("INSERT INTO requests VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
			fmt.Sprintf("r%d", i), now-float64(i), "gemini", "account", "key", "success", 200, raw); err != nil {
			b.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	b.Run("options", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			options, err := store.ModelKeyOptionsContext(b.Context())
			if err != nil || len(options["models"].([]string)) != 1 {
				b.Fatalf("unexpected options: %v, %v", options, err)
			}
		}
	})
	b.Run("metrics", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			result, err := store.scanMetrics(b.Context(), now-count, now, "", "")
			if err != nil || result.Totals.Requests != count {
				b.Fatalf("unexpected metrics result: %v", err)
			}
		}
	})
	// Simulate eight dashboard readers after each history revision.
	b.Run("dashboard_burst", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			store.invalidateMetrics()
			var wg sync.WaitGroup
			for range 8 {
				wg.Go(func() {
					result, err := store.DashboardMetricsContext(b.Context(), now-count, now, 24, "", "")
					if err != nil || result.Totals.Requests != count {
						b.Errorf("unexpected metrics result: %v", err)
					}
				})
			}
			wg.Wait()
		}
	})
	b.Run("filtered_page", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			items, total, err := store.encodedSummaryPage(b.Context(), 5, 50, QueryFilters{
				Protocol: "openai", Search: "fixture", MinElapsed: 100,
			})
			if err != nil || total != count || len(items) != 50 {
				b.Fatalf("unexpected filtered page: count=%d total=%d err=%v", len(items), total, err)
			}
		}
	})
	b.Run("replace_record", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, err := store.db.Exec("INSERT OR REPLACE INTO requests VALUES ('r0', ?, 'gemini', 'account', 'key', 'success', 200, ?)", now, raw)
			if err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkHistoryPersistPayload(b *testing.B) {
	for _, n := range []int{0, 32 << 10, 256 << 10} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			s := newTestHistory(b, 7, 1000)
			r := Record{RequestID: "fixture", Result: "success", StatusCode: 200,
				Protocol: "openai", StartedAt: float64(time.Now().Unix()),
				Model: "gemini", Usage: map[string]any{"prompt_tokens": 200}}
			if n > 0 {
				r.Payload = json.RawMessage(`{"contents":[{"parts":[{"text":"` + strings.Repeat("x", n) + `"}]}]}`)
			}
			b.ReportAllocs()
			for b.Loop() {
				s.Finish(r)
			}
		})
	}
}

func BenchmarkHistoryDetailDiagnostics(b *testing.B) {
	r := Record{RequestID: "history", Attempts: make([]Attempt, 32), Events: make([]Event, 100)}
	for i := range r.Attempts {
		r.Attempts[i].Error = "unavailable"
	}
	for i := range r.Events {
		r.Events[i].Message = "progress"
	}
	raw, err := json.Marshal(r)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		result, valid := decodeRecord(raw)
		if !valid || len(result.Events) != 100 || len(result.Attempts) != 32 {
			b.Fatal("incomplete detail")
		}
	}
}

// The SQLite summary projection includes a null for every absent counter.
func BenchmarkDecodeSummaryCounters(b *testing.B) {
	for _, counters := range []string{
		`"prompt_tokens":null,"completion_tokens":null,"total_tokens":null`,
		`"prompt_tokens":12,"completion_tokens":2,"total_tokens":14`,
	} {
		b.Run(counters, func(b *testing.B) {
			raw := []byte(`{"is_stream":1,` + counters + `}`)
			b.ReportAllocs()
			for b.Loop() {
				var row summaryData
				if err := json.Unmarshal(raw, &row); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
