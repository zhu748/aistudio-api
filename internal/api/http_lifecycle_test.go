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
			checkPartialUpload(t, srv, tc.method+" "+tc.path, fmt.Sprintf("Content-Length: %d\r\n\r\n{", tc.size), tc.status)
		})
	}
	if s.Memory.Used() != 0 {
		t.Fatal("in-flight memory retained after upload timeout")
	}
}

// A final reply must not wait for data the handler won't use, even if the
// operator disabled the total timeout. Cover implicit, buffered and flushed replies.
func TestEarlyReplyStopsUnreadUpload(t *testing.T) {
	s, _ := newTestServer(t, "fixture")
	s.Settings.MaxRequestBytes = 1024
	mux := http.NewServeMux()
	mux.Handle("/", s.Handler())
	mux.Handle("/flush", s.middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		w.(http.Flusher).Flush()
	})))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	const partial = "Content-Length: 2048\r\n\r\n{"
	checkPartialUpload(t, srv, "POST /v1/chat/completions", partial, 413)
	checkPartialUpload(t, srv, "OPTIONS /v1/messages", "Transfer-Encoding: chunked\r\n\r\n1\r\n{\r\n", 204)
	checkPartialUpload(t, srv, "GET /flush", partial, 400)
	checkPartialUpload(t, srv, "HEAD /", partial, 200)
}

func TestNativeProbationStopsUnreadUpload(t *testing.T) {
	s, _ := newTestServer(t, "fixture")
	expected := "candidate"
	s.nativeStarting.Store(&expected)
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	checkPartialUpload(t, srv, "POST /auth/session", "Content-Length: 20\r\n\r\n{", http.StatusServiceUnavailable)
}

// A complete body larger than net/http's input buffer still needs a socket
// read when the server replies early. Preserve HTTP/1 connection reuse.
func TestEarlyReplyAllowsCompleteUploadReuse(t *testing.T) {
	s, _ := newTestServer(t, "fixture")
	s.Settings.MaxRequestBytes = 1024
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	conn, err := net.DialTimeout("tcp", srv.Listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	rd := bufio.NewReader(conn)
	request := func(raw string, want int) {
		t.Helper()
		if _, err := io.WriteString(conn, raw); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(rd, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if _, err := io.Copy(io.Discard, resp.Body); err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != want || resp.Close {
			t.Fatalf("got %s, close=%v; want reusable %d", resp.Status, resp.Close, want)
		}
	}
	request("POST /v1/messages/count_tokens HTTP/1.1\r\nHost: localhost\r\nAuthorization: Bearer fixture\r\nContent-Length: 16384\r\n\r\n"+strings.Repeat("x", 16384), 413)
	request("GET /healthz HTTP/1.1\r\nHost: localhost\r\n\r\n", 200)
}

func checkPartialUpload(t *testing.T, srv *httptest.Server, route, partial string, status int) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", srv.Listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintf(conn, "%s HTTP/1.1\r\nHost: localhost\r\nAuthorization: Bearer fixture\r\n%s", route, partial)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: strings.Fields(route)[0]})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != status {
		t.Fatalf("want %d, got %s", status, resp.Status)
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
