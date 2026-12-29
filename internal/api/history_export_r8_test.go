package api

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aistudioapi/internal/history"
)

type smallExportSocketListener struct{ net.Listener }

func (l smallExportSocketListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		_ = c.(*net.TCPConn).SetWriteBuffer(4096)
	}
	return c, err
}

func TestHistoryExportReleasesStalledDownload(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode string
		h2   bool
	}{
		{"http1/write_timeout", "write_timeout", false},
		{"http1/request_timeout", "request_timeout", false},
		{"http1/shutdown", "shutdown", false},
		{"http2/write_timeout", "write_timeout", true},
		{"http2/shutdown", "shutdown", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, _ := newTestServer(t, "history-fixture")
			defer app.StartShutdown()
			app.Settings.StreamSendTimeout = .25
			releaseWait := time.Second
			// Check reuse only after the deadline on the previous successful
			// export would have expired, even on a race-instrumented build.
			reuseWait := 350 * time.Millisecond
			switch tc.mode {
			case "request_timeout":
				// The request timer includes serializing the multi-megabyte
				// snapshot before the first response byte. Allow that work
				// under -race while still requiring the request deadline,
				// rather than the 10-second write timeout, to free the gate.
				app.Settings.RequestTimeout = 2
				app.Settings.StreamSendTimeout = 10
				releaseWait = 3 * time.Second
				reuseWait = 2100 * time.Millisecond
			case "shutdown":
				app.Settings.StreamSendTimeout = 10
			}
			app.History.Finish(history.Record{
				RequestID: "req_export_fixture", Result: "success", Model: "fixture",
				StartedAt:  float64(time.Now().UnixMilli()) / 1000,
				ClientBody: strings.Repeat("synthetic export data; ", 100000),
			})

			const path = "/api/requests/export"
			firstDone := make(chan struct{})
			h := app.Handler()
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == path && r.URL.RawQuery == "" {
					defer close(firstDone)
				}
				h.ServeHTTP(w, r)
			}))
			if tc.h2 {
				srv.EnableHTTP2 = true
				srv.StartTLS()
			} else {
				srv.Listener = smallExportSocketListener{srv.Listener}
				srv.Start()
			}
			defer srv.Close()
			client := srv.Client()
			client.Timeout = 3 * time.Second
			makeRequest := func(path string) *http.Request {
				t.Helper()
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+path, nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer history-fixture")
				return req
			}
			var first *http.Response
			var err error
			if tc.h2 {
				// Do not consume the body, so HTTP/2 stream flow control
				// blocks the write once the client's buffer is full.
				client.Transport.(*http.Transport).HTTP2 = &http.HTTP2Config{MaxReceiveBufferPerStream: 65535}
				first, err = client.Do(makeRequest(path))
				if err == nil {
					defer first.Body.Close()
					if first.ProtoMajor != 2 {
						t.Fatalf("expected HTTP/2, got %s", first.Proto)
					}
				}
			} else {
				conn, dialErr := net.Dial("tcp", srv.Listener.Addr().String())
				if dialErr != nil {
					t.Fatal(dialErr)
				}
				defer conn.Close()
				if err := conn.(*net.TCPConn).SetReadBuffer(4096); err != nil {
					t.Fatal(err)
				}
				_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
				if err := makeRequest(path).Write(conn); err != nil {
					t.Fatal(err)
				}
				first, err = http.ReadResponse(bufio.NewReader(conn), nil)
			}
			if err != nil {
				t.Fatal(err)
			}
			if first.StatusCode != 200 || first.ContentLength < 1<<20 {
				t.Fatalf("first export: %v %d bytes", first.Status, first.ContentLength)
			}
			// Stop reading with most of the response still waiting on the server.
			files, err := filepath.Glob(filepath.Join(app.Settings.DataDir, ".history-export-*.json"))
			if err != nil || len(files) != 1 {
				t.Fatalf("want one active export, files=%v err=%v", files, err)
			}
			get := func(path string, trace *httptrace.ClientTrace) int {
				t.Helper()
				req := makeRequest(path)
				if trace != nil {
					req = req.WithContext(httptrace.WithClientTrace(req.Context(), trace))
				}
				resp, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				if _, err := io.Copy(io.Discard, resp.Body); err != nil {
					t.Fatal(err)
				}
				return resp.StatusCode
			}
			if status := get(path+"?model=empty", nil); status != 429 {
				t.Fatalf("the second export should remain bounded while the first is active, status=%d", status)
			}
			if tc.mode == "shutdown" {
				app.StartShutdown()
			}
			start := time.Now()
			select {
			case <-firstDone:
				t.Logf("stalled export released after %s", time.Since(start))
			case <-time.After(releaseWait):
				t.Fatal("stalled export still held the gate")
			}
			if _, err := os.Stat(files[0]); !os.IsNotExist(err) {
				t.Fatalf("temporary export not cleaned up: %v", err)
			}
			if app.exporting.Load() {
				t.Fatal("export gate not released")
			}
			if tc.mode == "shutdown" {
				return
			}
			if status := get(path+"?model=empty", nil); status != http.StatusOK {
				t.Fatalf("export after stalled request: %d", status)
			}
			// The successful export clears its write deadline before reuse.
			time.Sleep(reuseWait)
			reused := false
			if status := get("/health", &httptrace.ClientTrace{GotConn: func(got httptrace.GotConnInfo) {
				reused = got.Reused
			}}); status != http.StatusOK || !reused {
				t.Fatalf("request after a successful export: status=%d reused=%t", status, reused)
			}
		})
	}
}

func TestHistoryExportDuringShutdown(t *testing.T) {
	app, _ := newTestServer(t, "history-fixture")
	app.StartShutdown()
	req := httptest.NewRequest(http.MethodGet, "/api/requests/export", nil)
	req.Header.Set("Authorization", "Bearer history-fixture")
	w := httptest.NewRecorder()
	app.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable || app.exporting.Load() {
		t.Fatalf("shutdown export: HTTP %d, busy=%t", w.Code, app.exporting.Load())
	}
}
