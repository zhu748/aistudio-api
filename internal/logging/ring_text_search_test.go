package logging

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func seedTextSearchRing(t testing.TB, repeats int) {
	t.Helper()
	fillAuditRing(t, 0)
	body := strings.Repeat("Synthetic REQUEST log 慢查詢 ", repeats)
	for i := 1; i <= 5010; i++ {
		std.seq = int64(i)
		message := body
		if i%100 == 0 {
			message += " IMPORTANT Key"
		}
		std.pushLocked(Entry{
			RingSeq: std.seq, Level: "INFO", Category: "model", Message: message,
			RequestID: fmt.Sprint(i),
		})
	}
}

func TestRecentTextSearchKeepsNewestMatchesAcrossWrap(t *testing.T) {
	seedTextSearchRing(t, 1)
	for _, c := range []struct {
		search string
		want   []int64
		total  int
	}{
		{" REQUEST ", []int64{5010, 5009, 5008}, 5000},
		{"important kEY", []int64{5000, 4900, 4800}, 50},
		{"absent", []int64{}, 0},
	} {
		for _, order := range []string{"asc", "desc"} {
			want := slices.Clone(c.want)
			if order == "asc" {
				slices.Reverse(want)
			}
			rows, cursor := RecentSnapshot("INFO", 3, c.search, order, "model", "", "", "")
			full, total, countedCursor := QuerySnapshot("INFO", 3, c.search, order, "model", "", "", "")
			if rows == nil || len(rows) != len(want) || !slices.EqualFunc(rows, full, func(a, b Entry) bool { return a.RingSeq == b.RingSeq }) || total != c.total ||
				cursor != countedCursor || cursor.Seq != 5010 || cursor.Size != 5000 {
				t.Fatalf("search %q order %s returned %d recent, %d counted, %d total and cursor %+v", c.search, order, len(rows), len(full), total, cursor)
			}
			for i, seq := range want {
				if rows[i].RingSeq != seq {
					t.Errorf("search %q order %s item %d = %d, want %d", c.search, order, i, rows[i].RingSeq, seq)
				}
			}
		}
	}
}

func BenchmarkRecentTextSearch(b *testing.B) {
	seedTextSearchRing(b, 40)
	for _, c := range []struct {
		name, search string
		want         int
	}{
		{"dense", "request", 100},
		{"sparse", "important key", 50},
		{"missing", "absent", 0},
	} {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				rows, _ := RecentSnapshot("INFO", 100, c.search, "desc", "model", "", "", "")
				if len(rows) != c.want {
					b.Fatalf("got %d rows, want %d", len(rows), c.want)
				}
			}
		})
	}
}

// Scans reuse a single buffer across fields and rows. Search semantics must
// still match strings.ToLower, including width changes and invalid UTF-8.
func TestLogSearchUsesLowercaseSubstring(t *testing.T) {
	for _, query := range []string{"INFO", "key", "σ", "ς", "中K", "a�", "ⱥ", "x", "İ"} {
		matcher := entryMatcher{entryFilter: newEntryFilter("ALL", query, "", "", "", "")}
		for _, text := range []string{
			strings.Repeat("lowercase", 300) + "INFO", "i", "", "info", "eKEY", "前中Key", "a\xff",
			"Σ", "ς", "Ⱥ", "中文", "X", "aİ", "中K", "no MATCH",
		} {
			want := strings.Contains(strings.ToLower(text), strings.ToLower(query))
			if got := matcher.contains(text); got != want {
				t.Fatalf("query %q text %q: got %t, want %t", query, text, got, want)
			}
		}
	}
}
