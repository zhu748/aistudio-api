package api

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// A per-write timeout must not run while waiting for the next event. An
// expired HTTP/2 stream deadline resets the stream even with no pending write.
func TestHTTP2SendDeadlineEndsAfterFlush(t *testing.T) {
	for _, mode := range []string{"direct", "original", "replacement"} {
		t.Run(mode, func(t *testing.T) {
			app, _ := newTestServer(t, "")
			defer app.StartShutdown()
			app.Settings.StreamSendTimeout = .1
			release := make(chan struct{})
			producer := app.middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				sw := &sseWriter{w: w, sendTimeout: app.streamSendTimeout()}
				if err := sw.write("data: first\n\n"); err != nil {
					return
				}
				select {
				case <-r.Context().Done():
					return
				case <-release:
				}
				_ = sw.write("data: [DONE]\n\n")
			}))
			mux := http.NewServeMux()
			mux.Handle("/v1/chat/completions", producer)
			mux.Handle("/v1/request-resume", app.Handler())
			srv := httptest.NewUnstartedServer(mux)
			srv.EnableHTTP2 = true
			srv.StartTLS()
			defer srv.Close()
			trigger := sync.OnceFunc(func() { close(release) })
			defer trigger()
			client := srv.Client()
			client.Timeout = 3 * time.Second
			open := func(method, path string, body io.Reader) *bufio.Reader {
				t.Helper()
				req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+path, body)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer sk-test-key")
				if mode != "direct" {
					req.Header.Set("X-AIStudio-Run-Key", "31000000-0000-4000-8000-000000000055")
				}
				resp, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { resp.Body.Close() })
				if resp.ProtoMajor != 2 || resp.StatusCode != 200 {
					t.Fatalf("%s %s", resp.Proto, resp.Status)
				}
				rd := bufio.NewReader(resp.Body)
				if line, err := rd.ReadString('\n'); err != nil || line != "data: first\n" {
					t.Fatalf("first=%q err=%v", line, err)
				}
				return rd
			}
			rd := open("POST", "/v1/chat/completions", strings.NewReader(`{"model":"fixture","stream":true}`))
			if mode == "replacement" {
				rd = open("GET", "/v1/request-resume?replace=1", nil)
			}
			time.Sleep(2 * app.streamSendTimeout())
			trigger()
			if tail, err := io.ReadAll(rd); err != nil || string(tail) != "\ndata: [DONE]\n\n" {
				t.Fatalf("tail=%q err=%v", tail, err)
			}
		})
	}
}

// The final JSON is small enough to stay buffered until an explicit flush.
// A slow history write after generation must not consume the send timeout.
func TestUnarySendDeadlineEndsBeforeCleanup(t *testing.T) {
	app, _ := newTestServer(t, "")
	defer app.StartShutdown()
	app.Settings.StreamSendTimeout = .1
	h := app.middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		app.serveUnary(w, r, func(context.Context) (map[string]any, error) {
			return map[string]any{"ok": true}, nil
		}, func(m map[string]any) any { return m })
		time.Sleep(2 * app.streamSendTimeout())
	}))
	srv := httptest.NewUnstartedServer(h)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	client := srv.Client()
	client.Timeout = 3 * time.Second
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer sk-test-key")
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if res.ProtoMajor != 2 || res.StatusCode != http.StatusOK || err != nil || string(body) != "{\"ok\":true}\n" {
		t.Fatalf("%s HTTP %d: %q, %v", res.Proto, res.StatusCode, body, err)
	}
}

type generationDeadlines struct {
	*httptest.ResponseRecorder
	armed []time.Time
}

func (w *generationDeadlines) SetWriteDeadline(deadline time.Time) error {
	w.armed = append(w.armed, deadline)
	return nil
}

// Inspect the physical writer below both wrappers. The per-frame send
// timeout must not extend a shorter total timeout during a stalled write.
func TestGenerationWriteUsesEarlierDeadline(t *testing.T) {
	s, _ := newTestServer(t, "")
	defer s.StartShutdown()
	s.Settings.RequestTimeout = 60
	s.Settings.StreamSendTimeout = 120
	for _, key := range []string{"", "71000000-0000-4000-8000-000000000018"} {
		var total time.Time
		w := &generationDeadlines{ResponseRecorder: httptest.NewRecorder()}
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer sk-test-key")
		req.Header.Set("X-AIStudio-Run-Key", key)
		s.middleware(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
			total, _ = r.Context().Deadline()
			s.serveUnary(out, r, func(context.Context) (map[string]any, error) {
				return map[string]any{"ok": true}, nil
			}, func(v map[string]any) any { return v })
		})).ServeHTTP(w, req)
		if total.IsZero() || len(w.armed) != 2 || !w.armed[0].Equal(total) || !w.armed[1].IsZero() {
			t.Fatalf("keyed=%v: deadlines %v, want %v then clear", key != "", w.armed, total)
		}
	}
	// Shorter sends, attachment interrupts and post-timeout error replies
	// must keep their own deadlines.
	now := time.Now()
	w := &generationDeadlines{ResponseRecorder: httptest.NewRecorder()}
	for _, tc := range []struct{ total, send time.Time }{
		{now.Add(time.Minute), now.Add(time.Second)},
		{now.Add(time.Minute), now.Add(-time.Second)},
		{now.Add(-time.Second), now.Add(time.Second)},
	} {
		recorder := &statusRecorder{ResponseWriter: w, modelDeadline: tc.total}
		if err := recorder.SetWriteDeadline(tc.send); err != nil || !w.armed[len(w.armed)-1].Equal(tc.send) {
			t.Fatalf("changed physical deadline for %+v: %v, %v", tc, w.armed, err)
		}
	}
}
