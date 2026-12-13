package logging

import (
	"fmt"
	"slices"
	"testing"
)

func fillAuditRing(t testing.TB, total int) {
	t.Helper()
	saved := std
	std = &Logger{ring: make([]Entry, 5000), capacity: 5000, ringID: "fixture"}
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
