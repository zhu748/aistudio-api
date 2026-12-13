package api

import (
	"bufio"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestStreamPanicAbortsOriginalAndLiveResume(t *testing.T) {
	for _, tc := range []struct {
		name            string
		resume, replace bool
	}{
		{"without_resume", false, false},
		{"original", true, false},
		{"live_resume", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := newTestServer(t, "")
			t.Cleanup(srv.resumes.close)
			crash := make(chan struct{})
			trigger := sync.OnceFunc(func() { close(crash) })
			producerDone := make(chan struct{})
			production := srv.middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Has("healthy") {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				if err := (&sseWriter{w: w}).write("data: fixture-partial\n\n"); err != nil {
					panic(err)
				}
				<-crash
				panic("fixture stream processing failure")
			}))
			mux := http.NewServeMux()
			mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
				if !r.URL.Query().Has("healthy") {
					defer close(producerDone)
				}
				production.ServeHTTP(w, r)
			})
			mux.Handle("/v1/request-resume", srv.Handler())
			server := httptest.NewServer(mux)
			t.Cleanup(server.Close)
			t.Cleanup(trigger)
			client := server.Client()
			client.Timeout = 3 * time.Second
			const runKey = "e1000000-0000-4000-8000-000000000000"
			do := func(method, path, data string, resume bool) *http.Response {
				t.Helper()
				r, err := http.NewRequestWithContext(t.Context(), method, server.URL+path, strings.NewReader(data))
				if err != nil {
					t.Fatal(err)
				}
				r.Header.Set("Authorization", "Bearer sk-test-key")
				if resume {
					r.Header.Set("x-aistudio-run-key", runKey)
				}
				resp, err := client.Do(r)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { resp.Body.Close() })
				return resp
			}
			consumePartial := func(resp *http.Response) *bufio.Reader {
				t.Helper()
				reader := bufio.NewReader(resp.Body)
				line, err := reader.ReadString('\n')
				if resp.StatusCode != http.StatusOK || err != nil || line != "data: fixture-partial\n" {
					t.Fatalf("initial SSE status=%d line=%q read=%v", resp.StatusCode, line, err)
				}
				return reader
			}
			post := do(http.MethodPost, "/v1/chat/completions", `{"model":"fixture","stream":true}`, tc.resume)
			reader := consumePartial(post)
			if tc.replace {
				reader = consumePartial(do(http.MethodGet, "/v1/request-resume?replace=1", "", true))
			}
			trigger()
			tail, err := io.ReadAll(reader)
			if !errors.Is(err, io.ErrUnexpectedEOF) || string(tail) != "\n" {
				t.Errorf("stream should abort after the accepted frame: tail=%q err=%v", tail, err)
			}
			select {
			case <-producerDone:
			case <-time.After(3 * time.Second):
				t.Fatal("producer failed to clean up")
			}
			if tc.resume {
				replay := do(http.MethodGet, "/v1/request-resume", "", true)
				body, err := io.ReadAll(replay.Body)
				if err != nil || replay.StatusCode != http.StatusGone || !strings.Contains(string(body), "replay_unavailable") {
					t.Errorf("failed run was replayable: status=%d body=%s err=%v", replay.StatusCode, body, err)
				}
				r, ok := srv.History.Get(post.Header.Get("X-Request-Id"))
				if !ok || r.ProducerResult != "error" || r.DeliveryState != "broken" {
					t.Errorf("failure history not finalized: found=%v producer=%s delivery=%s", ok, r.ProducerResult, r.DeliveryState)
				}
				srv.resumes.mu.Lock()
				journalBytes := srv.resumes.bytes
				srv.resumes.mu.Unlock()
				if journalBytes != 0 {
					t.Errorf("failed run retained %d bytes in the resume journal", journalBytes)
				}
			}
			if srv.Memory.Used() != 0 {
				t.Errorf("request memory leaked after panic: %d bytes", srv.Memory.Used())
			}
			if healthy := do(http.MethodPost, "/v1/chat/completions?healthy=1", `{}`, false); healthy.StatusCode != http.StatusNoContent {
				t.Errorf("gateway did not remain available: status=%d", healthy.StatusCode)
			}
		})
	}
}
