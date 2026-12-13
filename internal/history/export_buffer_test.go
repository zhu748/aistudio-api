package history

import (
	"bytes"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestExportMixedCapturesRespectExactByteLimit(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "requests.sqlite3"), true, 7, 100)
	t.Cleanup(s.Close)
	now := float64(time.Now().Unix())
	body := strings.Repeat("中", 32<<10)
	for i, raw := range []string{
		"",
		" null ",
		`{"other":9007199254740993,"client_headers":[["Authorization","fixture"]],"body":"` + body + `"}`,
		`{ "id" : "plain" }`,
		`{"client_headers":"incorrect"}`,
		`{"Client_Headers":[["X-Page-Token","page"]],"id":"tail"}`,
	} {
		if _, err := s.db.Exec("INSERT INTO requests VALUES (?, ?, '', '', '', 'success', 200, ?)", strconv.Itoa(i), now-float64(i), raw); err != nil {
			t.Fatal(err)
		}
	}
	head := `[{"body":"` + body + `","client_headers":[["Authorization","[REDACTED]"]],"other":9007199254740993},{ "id" : "plain" }`
	full := head + `,{"Client_Headers":[["X-Page-Token","page"]],"id":"tail"}` + "]\n"
	for _, tc := range []struct {
		budget, count int
		want          string
	}{
		{len(full), 3, full},
		{len(full) - 1, 2, head + "]\n"},
	} {
		var dst bytes.Buffer
		result, err := s.Export(t.Context(), &dst, QueryFilters{}, true, tc.budget)
		if err != nil || result.Count != tc.count || result.Total != 6 || !result.Truncated || dst.String() != tc.want {
			t.Fatalf("budget=%d, result=%+v, bytes=%d, err=%v", tc.budget, result, dst.Len(), err)
		}
	}
}

func TestExportSkipsEmptyRowsButStopsAtOversizedDocument(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "requests.sqlite3"), true, 7, 100)
	t.Cleanup(s.Close)
	now := float64(time.Now().Unix())
	for i, raw := range []string{
		`{"id":"first"}`,
		"",
		`{"id":"second"}`,
		`{"large":"` + strings.Repeat("x", 1024) + `"}`,
		`{"id":"tail"}`,
	} {
		if _, err := s.db.Exec("INSERT INTO requests VALUES (?, ?, '', '', '', 'success', 200, ?)", strconv.Itoa(i), now-float64(i), raw); err != nil {
			t.Fatal(err)
		}
	}
	for _, limit := range []int{128, 2048} {
		var dst bytes.Buffer
		result, err := s.Export(t.Context(), &dst, QueryFilters{}, true, limit)
		if err != nil || !result.Truncated || result.Total != 5 {
			t.Fatalf("limit %d: %+v, %v", limit, result, err)
		}
		if limit == 128 {
			if result.Count != 2 || dst.String() != "[{\"id\":\"first\"},{\"id\":\"second\"}]\n" {
				t.Fatalf("export continued past a NULL placeholder or stopped on an empty row: %s", dst.String())
			}
		} else if result.Count != 4 || !strings.HasSuffix(dst.String(), ",{\"id\":\"tail\"}]\n") {
			t.Fatalf("complete export lost rows: %s", dst.String())
		}
	}
}

func BenchmarkHistoryExportCaptures(b *testing.B) {
	const count = 32
	for _, n := range []int{0, 32 << 10, 240 << 10} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			s := New(filepath.Join(b.TempDir(), "history.sqlite3"), true, 7, 1000)
			b.Cleanup(s.Close)
			rec := Record{Result: "success", StatusCode: 200, StartedAt: float64(time.Now().Unix())}
			if n > 0 {
				rec.ClientBody = strings.Repeat("x", n)
				rec.ClientHeaders = [][2]string{{"Authorization", "fixture"}, {"Content-Type", "application/json"}}
			}
			for i := range count {
				rec.RequestID = strconv.Itoa(i)
				s.Finish(rec)
			}
			b.ReportAllocs()
			for b.Loop() {
				result, err := s.Export(b.Context(), io.Discard, QueryFilters{}, true, 64<<20)
				if err != nil || result.Count != count || result.Truncated {
					b.Fatalf("export: %+v, %v", result, err)
				}
			}
		})
	}
}
