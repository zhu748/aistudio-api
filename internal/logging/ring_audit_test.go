package logging

import (
	"fmt"
	"reflect"
	"slices"
	"testing"
)

func fillAuditRing(t testing.TB, total int) {
	t.Helper()
	saved := std
	std = newLogger(5000)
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
	for range 4 {
		Info("server", "after clear")
	}
	rows, current := QuerySinceSeq(0, "INFO", "", "", "", "", "")
	if current.Capacity != 3 || current.Size != 3 || current.ClearedThrough != 5 || current.Seq != 9 ||
		len(rows) != 3 || rows[0].RingSeq != 7 || rows[1].RingSeq != 8 || rows[2].RingSeq != 9 {
		t.Fatalf("refill cursor %+v, rows %+v", current, rows)
	}
}

func TestQuerySnapshotBoundedFilterKeepsNewestAcrossWrap(t *testing.T) {
	fillAuditRing(t, 5010)
	// The ring spans [11,5010], of which 1667 have DEBUG level.
	for _, order := range []string{"asc", "desc"} {
		items, total, cursor := QuerySnapshot("INFO", 4, "", order, " MODEL ", "", "fixture", "")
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
	items, total, _ := QuerySnapshot("INFO", 4, "", "asc", "system", "", "", "")
	if items == nil || len(items) != 0 || total != 0 {
		t.Fatalf("no match returned items=%+v total=%d", items, total)
	}
	Clear()
	items, total, cursor := QuerySnapshot("INFO", 4, "", "asc", "", "", "", "")
	if items == nil || len(items) != 0 || total != 0 || cursor.ClearedThrough != 5010 {
		t.Fatalf("cleared ring returned items=%+v total=%d cursor=%+v", items, total, cursor)
	}
}

func BenchmarkQuerySnapshotFullRing(b *testing.B) {
	fillAuditRing(b, 5010)
	for _, level := range []string{"INFO", "ALL"} {
		b.Run(level, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				items, _, _ := QuerySnapshot(level, 100, "", "desc", "", "", "", "")
				if len(items) != 100 || items[0].RingSeq < 5009 {
					b.Fatal("expected recent records")
				}
			}
		})
	}
}

func TestRecentSnapshotMatchesCountedRowsAndCursor(t *testing.T) {
	fillAuditRing(t, 5010)
	for _, limit := range []int{1, 103, 5000, 0} {
		for _, order := range []string{"asc", "desc"} {
			for _, filter := range []struct{ level, search, category string }{
				{"ALL", "", ""}, {"INFO", "", "model"}, {"INFO", "49", "model"}, {"INFO", "", "system"},
			} {
				want, _, cursor := QuerySnapshot(filter.level, limit, filter.search, order, filter.category, "", "", "")
				got, recent := RecentSnapshot(filter.level, limit, filter.search, order, filter.category, "", "", "")
				if recent != cursor || !reflect.DeepEqual(got, want) {
					t.Fatalf("recent rows differ for %+v %s %d: %d vs %d, %+v vs %+v", filter, order, limit, len(got), len(want), recent, cursor)
				}
			}
		}
	}
}

// Model the short critical section shared by HTTP and SSE snapshots and
// concurrent log writers. Excludes formatting, redaction and disk operations.
func BenchmarkLiveRingMixedWrites(b *testing.B) {
	fillAuditRing(b, 5010)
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
