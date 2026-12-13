package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Treat writes like a sink without accumulating them in an httptest recorder.
type benchmarkSSEWriter struct{ http.ResponseWriter }

func (benchmarkSSEWriter) Write(p []byte) (int, error) { return len(p), nil }
func (benchmarkSSEWriter) Flush()                      {}

func BenchmarkSSEEventEncoding(b *testing.B) {
	text := strings.Repeat("fixture <>& ", 48)
	data := map[string]any{"type": "response.output_text.delta", "delta": text, "output_index": 0}
	sw := &sseWriter{w: benchmarkSSEWriter{}}
	b.SetBytes(int64(len(text)))
	b.ReportAllocs()
	for b.Loop() {
		if err := sw.event("response.output_text.delta", data); err != nil {
			b.Fatal(err)
		}
	}
}

// Measure forwarding and stream startup without network or JSON encoding.
func BenchmarkModelFrameForwarding(b *testing.B) {
	app := &Server{}
	for _, size := range []int{1, 32, 2048} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			parent := b.Context()
			first := map[string]any{"candidates": []any{map[string]any{"content": "test"}}}
			terminal := map[string]any{"candidates": []any{map[string]any{"finishReason": "STOP"}}}
			b.ReportAllocs()
			for b.Loop() {
				source := make(chan map[string]any, size)
				for range size - 1 {
					source <- first
				}
				source <- terminal
				close(source)
				ctx, cancel := context.WithCancel(parent)
				w := httptest.NewRecorder()
				output, ready := forwardModelFrames(ctx, ctx, source)
				_, stop, ok := app.beginSSEStream(w, ctx, ready, sseCommentHeartbeat, nil, nil)
				if !ok {
					b.Fatal("stream failed to start")
				}
				n := 0
				for frame := range output {
					n++
					if hasFinishReason(frame) != (n == size) {
						b.Fatal("terminal frame out of order")
					}
				}
				stop()
				cancel()
				if n != size {
					b.Fatalf("got %d frames, want %d", n, size)
				}
			}
		})
	}
}
