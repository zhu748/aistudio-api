package api

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A context deadline alone cannot interrupt a socket read. Exercise the HTTP/1
// server's automatic drain of unread request bytes, not just ServeHTTP.
func TestPartialUploadDeadline(t *testing.T) {
	s, _ := newTestServer(t, "fixture")
	s.Settings.RequestTimeout = .1
	s.Settings.MaxRequestBytes = 1024
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	for _, tc := range []struct {
		method, path string
		size, status int
	}{
		{"POST", "/v1/chat/completions", 20, 504},
		{"POST", "/v1/messages/count_tokens", 20, 504},
		{"POST", "/v1/chat/completions", 2048, 413},
		{"PUT", "/config/keepalive", 20, 400},
	} {
		t.Run(fmt.Sprintf("%s/%d", tc.path, tc.status), func(t *testing.T) {
			conn, err := net.DialTimeout("tcp", srv.Listener.Addr().String(), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if err := conn.SetDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			_, err = fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: localhost\r\nAuthorization: Bearer fixture\r\nContent-Length: %d\r\n\r\n{", tc.method, tc.path, tc.size)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if _, err := io.Copy(io.Discard, resp.Body); err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != tc.status {
				t.Fatalf("want %d, got %s", tc.status, resp.Status)
			}
		})
	}
	if s.Memory.Used() != 0 {
		t.Fatal("in-flight memory retained after upload timeout")
	}
}

type stalledConfigWriter struct {
	*httptest.ResponseRecorder
	started, release chan struct{}
}

func (w *stalledConfigWriter) WriteHeader(status int) {
	close(w.started)
	<-w.release
	w.ResponseRecorder.WriteHeader(status)
}

func TestStalledConfigReplyDoesNotBlockReaders(t *testing.T) {
	s, _ := newTestServer(t, "fixture")
	h := s.Handler()
	w := &stalledConfigWriter{httptest.NewRecorder(), make(chan struct{}), make(chan struct{})}
	put := httptest.NewRequest("PUT", "/config/keepalive", strings.NewReader(`{"interval":75}`))
	put.Header.Set("Authorization", "Bearer fixture")
	done := make(chan struct{})
	go func() { defer close(done); h.ServeHTTP(w, put) }()
	defer func() { close(w.release); <-done }()
	select {
	case <-w.started:
	case <-time.After(2 * time.Second):
		t.Fatal("update did not reach response")
	}
	get := httptest.NewRequest("GET", "/config/keepalive", nil)
	get.Header.Set("Authorization", "Bearer fixture")
	view := httptest.NewRecorder()
	read := make(chan struct{})
	go func() { defer close(read); h.ServeHTTP(view, get) }()
	select {
	case <-read:
		if view.Code != 200 || !strings.Contains(view.Body.String(), `"interval":75`) {
			t.Fatalf("committed setting not visible: %s", view.Body.String())
		}
	case <-time.After(time.Second):
		t.Fatal("a stalled response blocked the next configuration read")
	}
}

// Unlike a request timeout, shutdown should also release an interrupted upload
// when the operator intentionally disabled the total timeout.
func TestShutdownStopsPendingUpload(t *testing.T) {
	s, _ := newTestServer(t, "fixture")
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	conn, err := net.DialTimeout("tcp", srv.Listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err = conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprint(conn, "POST /v1/chat/completions HTTP/1.1\r\nHost: localhost\r\nAuthorization: Bearer fixture\r\nContent-Length: 8192\r\nExpect: 100-continue\r\n\r\n")
	if err != nil {
		t.Fatal(err)
	}
	rd := bufio.NewReader(conn)
	resp, err := http.ReadResponse(rd, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 100 || s.Memory.Used() == 0 {
		t.Fatalf("upload not admitted: %s", resp.Status)
	}
	s.StartShutdown()
	resp, err = http.ReadResponse(rd, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err = io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 503 || s.Memory.Used() != 0 || len(s.History.Active()) != 0 {
		t.Fatalf("status=%s, reserved=%d active=%d", resp.Status, s.Memory.Used(), len(s.History.Active()))
	}
	row, ok := s.History.Get(resp.Header.Get("X-Request-Id"))
	if !ok || row.StatusCode != 503 || row.Result != "cancelled" {
		t.Fatalf("record: found=%t status=%d result=%s", ok, row.StatusCode, row.Result)
	}
}
