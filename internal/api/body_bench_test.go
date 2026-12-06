package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"aistudioapi/internal/requestmemory"
)

func BenchmarkReadKnownModelBody(b *testing.B) {
	body := bytes.Repeat([]byte("x"), 4<<20)
	budget := requestmemory.NewBudget(32 << 20)
	b.ReportAllocs()
	b.SetBytes(int64(len(body)))
	for b.Loop() {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
		mem := requestmemory.NewRequest(budget)
		data, err := readBody(req.WithContext(mem.Context(req.Context())))
		mem.Close()
		if err != nil || len(data) != len(body) {
			b.Fatalf("read %d bytes: %v", len(data), err)
		}
	}
}
