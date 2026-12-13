package api

import (
	"net/http"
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
