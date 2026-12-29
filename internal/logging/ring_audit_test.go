package logging

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func fillAuditRing(t testing.TB, total, capacity int) {
	t.Helper()
	saved := std
	std = newLogger(capacity)
	std.ringID = "fixture"
	t.Cleanup(func() { std = saved })
	for i := 1; i <= total; i++ {
		level := "INFO"
		if i%3 == 0 {
			level = "DEBUG"
		}
		std.seq = int64(i)
		std.pushLocked(Entry{RingSeq: std.seq, Level: level, Name: "model", Category: "model", Model: "models/fixture", Message: fmt.Sprint(i)})
	}
}

func TestClearWrappedRingAndRefill(t *testing.T) {
	saved := std
	std = newLogger(3)
	t.Cleanup(func() { std = saved })
	for range 5 {
		Info("server", "before clear")
	}
	storage := std.ring
	removed, cleared := ClearWithCursor()
	if removed != 3 || cleared.Size != 0 || cleared.Capacity != 3 || cleared.ClearedThrough != 5 ||
		!reflect.DeepEqual(storage, make([]Entry, 3)) {
		t.Fatalf("cleared %d rows, cursor %+v, storage %+v", removed, cleared, storage)
	}
	// Idle polls must still observe a clear, even with a stale watermark.
	for _, after := range []int64{0, cleared.Seq} {
		if rows, cur := QuerySinceSeq(after, "INFO", "KeY", "model", "", "", ""); rows != nil || cur != cleared {
			t.Fatalf("after %d: got %v, %+v; want no rows, %+v", after, rows, cur, cleared)
		}
	}
	for range 4 {
		Info("server", "after clear")
	}
	rows, current := QuerySinceSeq(0, "INFO", "", "", "", "", "")
	if current.Capacity != 3 || current.Size != 3 || current.ClearedThrough != 5 || current.Seq != 9 ||
		len(rows) != 3 || rows[0].RingSeq != 7 || rows[1].RingSeq != 8 || rows[2].RingSeq != 9 {
		t.Fatalf("refill cursor %+v, rows %+v", current, rows)
	}
}

// Compare the bounded read with a chronological scan from sequence zero.
// Return the full match count for fixtures that also check selectivity.
func checkRecent(t *testing.T, level string, limit int, search, order, category, model string) ([]Entry, int, RingCursor) {
	t.Helper()
	got, cursor := RecentSnapshot(level, limit, search, order, category, "", model, "")
	want, full := QuerySinceSeq(0, level, search, category, "", model, "")
	total := len(want)
	if limit > 0 && total > limit {
		want = want[total-limit:]
	}
	if strings.ToLower(strings.TrimSpace(order)) != "asc" {
		slices.Reverse(want)
	}
	if want == nil {
		want = []Entry{}
	}
	if cursor != full || !reflect.DeepEqual(got, want) {
		t.Fatalf("recent rows differ for %q %d %q %q %q %q: %d vs %d, %+v vs %+v", level, limit, search, order, category, model, len(got), len(want), cursor, full)
	}
	return got, total, cursor
}

func TestRecentSnapshotBoundedFilterKeepsNewestAcrossWrap(t *testing.T) {
	fillAuditRing(t, 5010, 5000)
	// The ring spans [11,5010], of which 1667 have DEBUG level.
	for _, order := range []string{"asc", "desc"} {
		items, total, cursor := checkRecent(t, "INFO", 4, "", order, " MODEL ", "fixture")
		if total != 3333 || cursor.ID != "fixture" || cursor.Seq != 5010 || cursor.Size != 5000 {
			t.Fatalf("total=%d, cursor=%+v", total, cursor)
		}
		want := []int64{5005, 5006, 5008, 5009}
		if order == "desc" {
			slices.Reverse(want)
		}
		var got []int64
		for _, item := range items {
			got = append(got, item.RingSeq)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%s got %v, want %v", order, got, want)
		}
	}
	items, total, _ := checkRecent(t, "INFO", 4, "", "asc", "system", "")
	if items == nil || len(items) != 0 || total != 0 {
		t.Fatalf("no match returned items=%+v total=%d", items, total)
	}
	Clear()
	items, total, cursor := checkRecent(t, "INFO", 4, "", "asc", "", "")
	if items == nil || len(items) != 0 || total != 0 || cursor.ClearedThrough != 5010 {
		t.Fatalf("cleared ring returned items=%+v total=%d cursor=%+v", items, total, cursor)
	}
}

func BenchmarkRecentSnapshotFullRing(b *testing.B) {
	fillAuditRing(b, 5010, 5000)
	for _, level := range []string{"INFO", "ALL"} {
		b.Run(level, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				items, _ := RecentSnapshot(level, 100, "", "desc", "", "", "", "")
				if len(items) != 100 || items[0].RingSeq < 5009 {
					b.Fatal("expected recent records")
				}
			}
		})
	}
}

func TestRecentSnapshotMatchesCountedRowsAndCursor(t *testing.T) {
	// The full-size ring is covered separately. This matrix exercises all
	// limit, ordering and filter combinations on a small wrapped ring.
	const capacity = 37
	fillAuditRing(t, 49, capacity)
	for _, limit := range []int{1, 10, capacity, capacity + 1, 0, -1} {
		for _, order := range []string{"asc", "desc", " AsC "} {
			for _, filter := range []struct{ level, search, category string }{
				{"ALL", "", ""}, {"INFO", "", "model"}, {"INFO", "4", "model"}, {"INFO", "", "system"},
			} {
				checkRecent(t, filter.level, limit, filter.search, order, filter.category, "")
			}
		}
	}
}

// Model the short critical section shared by HTTP and SSE snapshots and
// concurrent log writers. Excludes formatting, redaction and disk operations.
func BenchmarkLiveRingMixedWrites(b *testing.B) {
	fillAuditRing(b, 5010, 5000)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			std.mu.Lock()
			std.seq++
			seq := std.seq
			std.pushLocked(Entry{Level: "INFO", Category: "model", RingSeq: seq})
			std.mu.Unlock()
			rows, cursor := RecentSnapshot("INFO", 100, "", "desc", "model", "", "", "")
			if len(rows) != 100 || rows[0].RingSeq != cursor.Seq || cursor.Seq < seq {
				b.Error("writer watermark missing from live snapshot")
			}
		}
	})
}

func TestMemoryLogPageCountsBeforeSlicing(t *testing.T) {
	fillAuditRing(t, 5010, 5000)
	for _, tc := range []struct {
		order string
		page  int
		want  []int64
	}{
		{"desc", 1, []int64{5009, 5008}},
		{"desc", 2, []int64{5006, 5005}},
		{"desc", 1667, []int64{11}},
		{"desc", 1668, []int64{}},
		{" AsC ", 2, []int64{14, 16}},
	} {
		page, err := QueryArchivePageWithPositions(t.Context(), "INFO", "", tc.order, "model", "", "fixture", "", tc.page, 2, true)
		if err != nil || page.Source != "memory" || page.Total != 3333 || page.Capacity != 5000 || page.Entries == nil {
			t.Fatalf("page %d: %+v, %v", tc.page, page, err)
		}
		got := make([]int64, len(page.Entries))
		for i := range page.Entries {
			got[i] = page.Entries[i].RingSeq
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("page %d: got %v, want %v", tc.page, got, tc.want)
		}
	}
}

func TestLevelChangesAndQueryAliases(t *testing.T) {
	fillAuditRing(t, 0, 5000)
	if got := Level(); got != "INFO" {
		t.Fatalf("initial level = %q", got)
	}
	for _, tc := range []struct{ input, below, want string }{
		{" WARN ", "INFO", "WARNING"},
		{"fatal", "ERROR", "CRITICAL"},
		{"error", "warn", "ERROR"},
		{"unknown", "DEBUG", "INFO"},
		{" debug ", "", "DEBUG"},
		{"ALL", "DEBUG", "INFO"},
	} {
		SetLevel(tc.input)
		if got := Level(); got != tc.want {
			t.Fatalf("SetLevel(%q) = %q, want %q", tc.input, got, tc.want)
		}
		if tc.below != "" {
			Log(tc.below, "fixture", "below threshold")
		}
		Log(tc.input, "fixture", "at threshold")
	}
	// ALL includes DEBUG only as a read filter, not as a write threshold.
	for level, want := range map[string]string{
		" all ":   "WARNING CRITICAL ERROR INFO DEBUG INFO",
		"bad":     "WARNING CRITICAL ERROR INFO INFO",
		"warn":    "WARNING CRITICAL ERROR",
		" Fatal ": "CRITICAL",
	} {
		rows, _ := QuerySinceSeq(0, level, "", "", "", "", "")
		var got []string
		for _, row := range rows {
			got = append(got, row.Level)
		}
		if strings.Join(got, " ") != want {
			t.Errorf("query %q: got %v, want %s", level, got, want)
		}
	}
}
