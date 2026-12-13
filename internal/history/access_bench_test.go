package history

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func BenchmarkHistoryWithLargePayloads(b *testing.B) {
	const count = 2500
	store := New(filepath.Join(b.TempDir(), "history.sqlite3"), true, 7, count)
	b.Cleanup(store.Close)
	if store.db == nil {
		b.Fatal("failed to open history database")
	}
	now := float64(time.Now().Unix())
	tx, err := store.db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	defer tx.Rollback()
	raw := store.payload(Record{
		Model: "gemini", Protocol: "openai", ElapsedMs: new(200.0),
		AccountName: "fixture account", Attempts: []Attempt{{StatusCode: 200}},
		Usage: map[string]any{"total_tokens": 25}, ClientBody: strings.Repeat("x", 32<<10),
	})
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
			options, err := store.OptionsContext(b.Context())
			if err != nil || len(options["models"].([]string)) != 1 {
				b.Fatalf("unexpected options: %v, %v", options, err)
			}
		}
	})
	b.Run("metrics", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			result, err := store.Metrics(now-count, now, "", "")
			if err != nil || result["totals"].(map[string]any)["requests"] != count {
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
					if err != nil || result["totals"].(map[string]any)["requests"] != count {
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
			items, total, err := store.QuerySummaries(b.Context(), 5, 50, QueryFilters{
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
			s := New(filepath.Join(b.TempDir(), "history.sqlite3"), true, 7, 1000)
			b.Cleanup(s.Close)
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
