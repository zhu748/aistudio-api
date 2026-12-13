package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aistudioapi/internal/config"
	"aistudioapi/internal/history"
	"aistudioapi/internal/logging"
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

// Keep the upload, history tracking and real adapter preflight, without network
// or SQLite noise. The invalid final message deliberately stops before generation.
func BenchmarkCompatGenerationPreflight(b *testing.B) {
	dir := b.TempDir()
	cfg := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfg, []byte("api_keys: [sk-test-key]"), 0600); err != nil {
		b.Fatal(err)
	}
	b.Setenv("AISTUDIO_CONFIG_FILE", cfg)
	config.Invalidate()
	b.Cleanup(config.Invalidate)
	level := logging.Level()
	logging.SetLevel("ERROR")
	b.Cleanup(func() { logging.SetLevel(level) })
	hist := history.New("", false, 7, 1000)
	b.Cleanup(hist.Close)
	s := NewServer(&config.Settings{
		DataDir: dir, MaxRequestBytes: 4 << 20,
		MaxConcurrentRequests: 4, InflightMemoryBytes: 32 << 20,
	}, nil, nil, nil, nil, nil, nil, nil, nil, hist)
	b.Cleanup(s.StartShutdown)
	h := s.Handler()
	for _, size := range []int{128, 1 << 20} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			body := []byte(`{"model":"fixture","stream":true,"messages":[{"role":"user","content":"` + string(bytes.Repeat([]byte("x"), size)) + `"},42]}`)
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			for b.Loop() {
				r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
				r.Header.Set("Authorization", "Bearer sk-test-key")
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				if w.Code != 400 {
					b.Fatalf("got %d: %s", w.Code, w.Body)
				}
			}
		})
	}
}

// Measure the reader and JSON response, excluding SQLite and authentication.
func BenchmarkClientCaptureRead(b *testing.B) {
	s := NewServer(&config.Settings{DataDir: b.TempDir()}, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	b.Cleanup(s.StartShutdown)
	for _, item := range []struct {
		name, text string
		legacy     bool
	}{
		{"240KiB", `{"padding":"` + strings.Repeat("x", 240<<10) + `中<&>","password":"fixture"}`, false},
		{"500Messages", `{"messages":[` + strings.Repeat(`{"role":"user","content":"hello"},`, 499) + `{"role":"user","content":"hello"}]}`, false},
		{"legacyText", strings.Repeat("中文", 41000), true},
	} {
		rec := history.Record{RequestID: "req_demo", Payload: json.RawMessage(item.text)}
		if item.legacy {
			rec.ClientBody = item.text
			rec.Payload = nil
		}
		for _, query := range []string{"preview=1", "download=1", "preview=0"} {
			b.Run(item.name+"/"+query, func(b *testing.B) {
				b.ReportAllocs()
				req := httptest.NewRequest(http.MethodGet, "/api/requests/req_demo/payload?"+query, nil)
				for b.Loop() {
					w := httptest.NewRecorder()
					s.handleRequestPayload(w, req, rec)
					if w.Code != 200 {
						b.Fatal(w.Code)
					}
				}
			})
		}
	}
}
