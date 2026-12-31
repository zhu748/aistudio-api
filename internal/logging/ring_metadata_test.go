package logging

import (
	"runtime"
	"testing"
	"weak"
)

func TestRingMetadataDetachedAtInputAndReadBoundaries(t *testing.T) {
	fillAuditRing(t, 1, 4)
	marker := new([1024]byte)
	discarded := weak.Make(marker)
	std.ring[0].SigMeta = map[string]any{"fixture": marker}
	counts := map[string]int{"count": 1}
	WithMeta("INFO", "test", "r", "", "", "", map[string]any{"nested": []any{counts}}, "sample")
	counts["count"] = 99
	std.seq++
	std.pushLocked(Entry{RingSeq: std.seq, Level: "DEBUG", SigMeta: std.ring[0].SigMeta})

	recent := func() []Entry {
		rows, _ := RecentSnapshot("INFO", 1, "sample", "asc", "", "", "", "")
		return rows
	}
	since, _ := QuerySinceSeq(0, "INFO", "sample", "", "", "", "")
	page, err := QueryArchivePageWithPositions(t.Context(), "ALL", "", "asc", "", "", "", "", 2, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	snapshots := [][]Entry{recent(), since, page.Entries}
	check := func(rows []Entry) {
		t.Helper()
		if len(rows) != 1 || rows[0].Message != "sample" {
			t.Fatalf("wrong rows: %v", rows)
		}
		m := rows[0].SigMeta["nested"].([]any)[0].(map[string]int)
		if m["count"] != 1 {
			t.Fatalf("ring metadata aliased: %v", m)
		}
		m["count"] = 42
	}
	for _, rows := range snapshots {
		check(rows)
	}
	check(recent())
	Clear()
	runtime.GC()
	if discarded.Value() != nil {
		t.Fatal("a snapshot retained the excluded row after the ring was cleared")
	}
	runtime.KeepAlive(snapshots)
}
