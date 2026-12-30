package logging

import "testing"

func TestRingMetadataDetachedAtInputAndReadBoundaries(t *testing.T) {
	fillAuditRing(t, 0, 4)
	counts := map[string]int{"count": 1}
	metadata := map[string]any{"nested": []any{counts}}
	WithMeta("INFO", "test", "r", "", "", "", metadata, "sample")
	counts["count"] = 99

	recent := func() []Entry {
		rows, _ := RecentSnapshot("ALL", 1, "", "asc", "", "", "", "")
		return rows
	}
	since := func() []Entry {
		rows, _ := QuerySinceSeq(0, "ALL", "", "", "", "", "")
		return rows
	}
	page := func() []Entry {
		p, err := QueryArchivePageWithPositions(t.Context(), "ALL", "", "asc", "", "", "", "", 1, 1, false)
		if err != nil {
			t.Fatal(err)
		}
		return p.Entries
	}
	for _, read := range []func() []Entry{recent, since, page, recent} {
		rows := read()
		if len(rows) != 1 {
			t.Fatal("expected one row")
		}
		m := rows[0].SigMeta["nested"].([]any)[0].(map[string]int)
		if m["count"] != 1 {
			t.Fatalf("ring metadata aliased: %v", m)
		}
		m["count"] = 42
	}
}
