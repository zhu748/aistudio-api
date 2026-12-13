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

// Include event framing and, when enabled, storage of exactly one
// replay record. The downstream accepts data without buffering it.
func BenchmarkModelEventEncoding(b *testing.B) {
	for _, keyed := range []bool{false, true} {
		for _, size := range []int{512, 65536, 2 << 20} {
			b.Run(fmt.Sprintf("bytes=%d/keyed=%v", size, keyed), func(b *testing.B) {
				data := map[string]any{"type": "response.output_text.delta", "delta": strings.Repeat("a", size), "output_index": 0}
				sink := benchmarkSSEWriter{httptest.NewRecorder()}
				sw := &sseWriter{w: &statusRecorder{ResponseWriter: sink}}
				var reg *resumeRegistry
				var run *resumeRun
				if keyed {
					reg = newResumeRegistry()
					ctx, cancel := context.WithCancel(b.Context())
					defer cancel()
					a := &resumeAttachment{Context: ctx, cancel: cancel}
					run, _ = reg.create(reg.ownerMAC("fixture"), reg.runMAC("fixture"), "req_fixture", func() {}, defaultGrace, a)
					run.protocol = "responses"
					rw := &resumeWriter{ResponseWriter: sw.w, run: run, reg: reg, attachment: a}
					rw.Header().Set("Content-Type", "text/event-stream")
					rw.WriteHeader(http.StatusOK)
					sw.w = rw
				}
				b.SetBytes(int64(size))
				b.ReportAllocs()
				for b.Loop() {
					if err := sw.eventWithKind("response.output_text.delta", data, contentSSEFrame); err != nil {
						b.Fatal(err)
					}
					if keyed {
						if len(run.records) != 1 || run.broken || len(run.records[0].data) < size {
							b.Fatal("expected one complete replay record")
						}
						reg.reserve(run.owner, -run.bytes)
						run.bytes = 0
						run.records[0] = resumeRecord{}
						run.records = run.records[:0]
					}
				}
			})
		}
	}
}
