package gateway

import (
	"testing"

	"aistudioapi/internal/requestmemory"
	"aistudioapi/internal/upstreamdump"
)

func BenchmarkBufferedCapture(b *testing.B) {
	body := make([]byte, 4<<20)
	for _, limit := range []struct {
		name string
		max  int
	}{
		{"complete", len(body)},
		{"sample-only", upstreamdump.SampleBytes},
	} {
		b.Run(limit.name, func(b *testing.B) {
			budget := requestmemory.NewBudget(4 * len(body))
			b.ReportAllocs()
			for b.Loop() {
				capture := responseCapture{limit: limit.max, extended: limit.max > upstreamdump.SampleBytes,
					reservation: requestmemory.NewRequest(budget)}
				capture.takeBuffered(body)
				if len(capture.data) != limit.max || capture.total != int64(len(body)) {
					b.Fatal("capture length mismatch")
				}
				capture.reservation.Close()
			}
		})
	}
}

func TestBufferedTransferPreservesCaptureLimitsAndAccounting(t *testing.T) {
	const sample = upstreamdump.SampleBytes
	for _, tt := range []struct {
		name            string
		size, capacity  int
		limit, budget   int
		extended, alias bool
		want            int
		reason          string
	}{
		{"complete", 2 * sample, 2 * sample, 2 * sample, 8 * sample, true, true, 2 * sample, ""},
		{"sample only", 2 * sample, 2 * sample, sample, 8 * sample, false, false, sample, ""},
		{"configured truncation", 3 * sample, 3 * sample, 2 * sample, 8 * sample, true, false, 2 * sample, "capture_size_limit"},
		{"memory rejection", 2 * sample, 2 * sample, 2 * sample, 1, true, false, sample, "capture_memory_limit"},
		{"oversized backing", 2 * sample, 4 * sample, 4 * sample, 8 * sample, true, false, 2 * sample, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := make([]byte, tt.size, tt.capacity)
			body[0], body[tt.want-1] = 1, 2
			budget := requestmemory.NewBudget(tt.budget)
			capture := responseCapture{limit: tt.limit, extended: tt.extended, reservation: requestmemory.NewRequest(budget)}
			capture.takeBuffered(body)
			if capture.total != int64(len(body)) || len(capture.data) != tt.want || capture.reason != tt.reason ||
				capture.data[0] != 1 || capture.data[tt.want-1] != 2 {
				t.Fatalf("incorrect capture: len=%d total=%d reason=%q", len(capture.data), capture.total, capture.reason)
			}
			if alias := &capture.data[0] == &body[0]; alias != tt.alias {
				t.Fatalf("body ownership transfer=%t, want %t", alias, tt.alias)
			}
			if got := budget.Used(); got != 4*max(0, tt.want-sample) {
				t.Fatalf("reserved=%d want %d", got, 4*max(0, tt.want-sample))
			}
			capture.reservation.Close()
			if budget.Used() != 0 {
				t.Fatal("capture reservation leaked")
			}
		})
	}
}

func TestStreamCaptureCopiesBorrowedBytes(t *testing.T) {
	buf := []byte("fixture")
	capture := responseCapture{limit: upstreamdump.SampleBytes}
	capture.add(buf)
	buf[0] = 'X'
	if string(capture.data) != "fixture" {
		t.Fatal("reused stream read buffer changed captured diagnostics")
	}
}
