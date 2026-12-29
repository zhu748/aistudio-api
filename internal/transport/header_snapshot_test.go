package transport

import (
	"net/http"
	"slices"
	"strconv"
	"testing"
)

func TestHeaderSnapshotKeepsRepeatedValuesAndOwnsItsEntries(t *testing.T) {
	h := http.Header{"Z-Last": {"one", "two"}, "A-First": {"first"}, "Unused": nil}
	got := SnapshotHeaders(h)
	h["Z-Last"][0] = "changed"
	want := [][2]string{{"A-First", "first"}, {"Z-Last", "one"}, {"Z-Last", "two"}}
	if !slices.Equal(got, want) {
		t.Fatalf("header snapshot=%v, want %v", got, want)
	}
}

func BenchmarkSnapshotRepeatedHeaders(b *testing.B) {
	h := make(http.Header, 32)
	for i := range 32 {
		h["Fixture-"+strconv.Itoa(i)] = []string{"value-1", "value-2", "value-3"}
	}
	b.ReportAllocs()
	for b.Loop() {
		if len(SnapshotHeaders(h)) != 96 {
			b.Fatal("header count changed")
		}
	}
}
