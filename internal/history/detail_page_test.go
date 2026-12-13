package history

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDetailReadsPreserveTextAndBorrowedRows(t *testing.T) {
	for _, enc := range []string{"UTF-8", "UTF-16le", "UTF-16be"} {
		t.Run(enc, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "history.sqlite3")
			db, err := sql.Open("sqlite", sqliteDSN(path))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err = db.Exec("PRAGMA encoding = '" + enc + "'; " + requestsSchema); err != nil {
				t.Fatal(err)
			}
			if err = db.Close(); err != nil {
				t.Fatal(err)
			}
			s := New(path, true, 7, 100)
			t.Cleanup(s.Close)
			if s.db == nil {
				t.Fatal("history unavailable")
			}
			var actual string
			if err := s.db.QueryRow("PRAGMA encoding").Scan(&actual); err != nil || actual != enc {
				t.Fatalf("encoding = %q: %v", actual, err)
			}
			now := float64(time.Now().Unix())
			for i := range 4 {
				id := fmt.Sprintf("req_%d", i)
				s.Finish(Record{RequestID: id, StartedAt: now - float64(i), Result: "success", Model: "示例", Payload: json.RawMessage(`{"id":"` + id + `","n":9007199254740993}`)})
			}
			if _, err := s.db.Exec("INSERT INTO requests VALUES ('empty',?,'','','','error',500,'')", now+1); err != nil {
				t.Fatal(err)
			}
			details, total, err := s.QueryPage(t.Context(), 1, 50, QueryFilters{})
			if err != nil || total != 5 || len(details) != 4 {
				t.Fatalf("details: %d/%d %v", len(details), total, err)
			}
			summaries, total, err := s.QuerySummaries(t.Context(), 1, 50, QueryFilters{Result: "success"})
			if err != nil || total != 4 || len(summaries) != 4 {
				t.Fatalf("summaries: %d/%d %v", len(summaries), total, err)
			}
			for i, row := range details {
				id := fmt.Sprintf("req_%d", i)
				expected := `{"id":"` + id + `","n":9007199254740993}`
				one, ok, err := s.GetContext(t.Context(), id)
				var summary RequestSummary
				if err != nil || !ok || json.Unmarshal(summaries[i], &summary) != nil || summary.RequestID != id || summary.Model != "示例" ||
					row.RequestID != id || row.Model != "示例" || string(row.Payload) != expected || one.Model != row.Model || string(one.Payload) != expected {
					t.Fatalf("row %d: detail=%s, single=%s, summary=%s, err=%v", i, row.Payload, one.Payload, summaries[i], err)
				}
			}
			if _, err := s.db.Exec(`INSERT INTO finished_requests VALUES ('missing',?,'','','','error',500,'{}')`, now); err != nil {
				t.Fatal(err)
			}
			if _, _, err := s.QueryPage(t.Context(), 1, 50, QueryFilters{}); err == nil {
				t.Fatal("missing detail was silently ignored")
			}
		})
	}
}

func BenchmarkHistoryDetailPage(b *testing.B) {
	const count = 32
	for _, n := range []int{0, 32 << 10, 240 << 10} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			s := New(filepath.Join(b.TempDir(), "requests.sqlite3"), true, 7, count)
			b.Cleanup(s.Close)
			now := float64(time.Now().Unix())
			for i := range count {
				rec := Record{RequestID: fmt.Sprintf("req_%d", i), StartedAt: now - float64(i), Result: "success", StatusCode: 200, Model: "fixture", Usage: map[string]any{"total_tokens": 7}}
				if n > 0 {
					rec.Payload = json.RawMessage(`{"text":"` + strings.Repeat("x", n) + `"}`)
				}
				s.Finish(rec)
			}
			b.Run("single", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					item, ok, err := s.GetContext(b.Context(), "req_0")
					if err != nil || !ok || item.Model != "fixture" {
						b.Fatal(err)
					}
				}
			})
			b.Run("summaries", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					items, total, err := s.QuerySummaries(b.Context(), 1, count, QueryFilters{})
					if err != nil || total != count || len(items) != count {
						b.Fatal(err)
					}
				}
			})
			for _, size := range []int{1, count} {
				b.Run(fmt.Sprint(size), func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						items, total, err := s.QueryPage(b.Context(), 1, size, QueryFilters{})
						if err != nil || total != count || len(items) != size || items[size-1].Model != "fixture" {
							b.Fatalf("detail count %d/%d, err=%v", len(items), total, err)
						}
					}
				})
			}
		})
	}
}

func TestSummaryProjectionPreservesOptionalFieldsAndIntegerCounts(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "history.sqlite3"), true, 7, 100)
	t.Cleanup(s.Close)
	now := float64(time.Now().Unix())
	for i, raw := range []string{
		`{"is_stream":1.0,"protocol":"openai","attempts":[{}],"elapsed_ms":1.5,"first_byte_ms":0,"usage":{"prompt_tokens":9007199254740993,"completion_tokens":2}}`,
		`{"is_stream":null,"elapsed_ms":"unknown","first_byte_ms":"unknown","usage":{"total_tokens":9007199254740993}}`,
		`{"stage":42,"usage":{"prompt_tokens":9223372036854775807,"completion_tokens":1}}`,
		`{}`,
	} {
		if _, err := s.db.Exec("INSERT INTO requests VALUES (?, ?, 'model', '', '', 'success', 200, ?)", fmt.Sprintf("req_%d", i), now-float64(i), raw); err != nil {
			t.Fatal(err)
		}
	}
	rows, n, err := s.QuerySummaryPage(t.Context(), 1, 50, QueryFilters{})
	if err != nil || n != 4 || len(rows) != 4 {
		t.Fatalf("summary page: rows=%d total=%d err=%v", len(rows), n, err)
	}
	for i, row := range rows {
		total, err := json.Marshal(row.TotalTokens)
		want := []string{"9007199254740995", "9007199254740993", "null", "null"}[i]
		if err != nil || string(total) != want {
			t.Fatalf("row %d tokens = %s (%v), want %s", i, total, err, want)
		}
		if i == 0 {
			if !row.IsStream || row.Protocol == nil || *row.Protocol != "openai" || row.AttemptCount != 1 ||
				row.ElapsedMs == nil || *row.ElapsedMs != 1.5 || row.FirstByteMs == nil || *row.FirstByteMs != 0 {
				t.Fatalf("lost first row fields: %+v", row)
			}
		} else if row.IsStream || row.Protocol != nil || row.AttemptCount != 0 || row.ElapsedMs != nil || row.FirstByteMs != nil || row.Stage != nil {
			t.Fatalf("row %d inherited fields or reported an unknown duration: %+v", i, row)
		}
	}
}
