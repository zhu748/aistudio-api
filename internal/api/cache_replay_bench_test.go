package api

import (
	"fmt"
	"strings"
	"testing"

	"aistudioapi/internal/config"
)

func BenchmarkCacheReplayEventEncoding(b *testing.B) {
	for _, size := range []int{512, 65536, 2 << 20} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			payload := map[string]any{"type": "response.output_text.delta", "delta": strings.Repeat("a", size)}
			reg := newCacheReplayRegistry()
			entry, _ := reg.acquireStream("fixture", "fixture", config.CacheReplaySettings{}, nil)
			b.SetBytes(int64(size))
			b.ReportAllocs()
			for b.Loop() {
				frame, err := formatSSEEventBytes("response.output_text.delta", payload)
				if err != nil || !reg.pushStreamChunk(entry, frame, "response.output_text.delta", payload, false, false) || !entry.hasContent {
					b.Fatalf("recording event failed: %v", err)
				}
				entry.chunks[0] = replayChunk{}
				entry.chunks = entry.chunks[:0]
				entry.totalBytes = 0
			}
		})
	}
}
