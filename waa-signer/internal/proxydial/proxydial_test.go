package proxydial

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestConnectDialerPreservesPreReadBytesAndStreamsBeyondLimit(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	tailPayload := bytes.Repeat([]byte("Z"), maxConnectResponseBytes+8192)
	serverErr := make(chan error, 1)
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			serverErr <- acceptErr
			return
		}
		defer conn.Close()
		req, readErr := http.ReadRequest(bufio.NewReader(conn))
		if readErr != nil {
			serverErr <- readErr
			return
		}
		if req.Method != http.MethodConnect {
			serverErr <- errors.New("expected CONNECT request")
			return
		}
		// Write 200 OK headers + initial tunnel payload in a single TCP write to trigger bufio pre-read
		firstPacket := append([]byte("HTTP/1.1 200 Connection Established\r\n\r\nPRE-READ-HEADER-TAIL:"), tailPayload...)
		_, writeErr := conn.Write(firstPacket)
		serverErr <- writeErr
	}()

	proxyURL, err := url.Parse("http://" + ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	d, err := Dialer(proxyURL)
	if err != nil {
		t.Fatal(err)
	}

	conn, err := d.DialContext(context.Background(), "tcp", "aistudio.google.com:443")
	if err != nil {
		t.Fatalf("DialContext failed: %v", err)
	}
	defer conn.Close()

	got, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("ReadAll on tunneled conn failed: %v", err)
	}
	want := append([]byte("PRE-READ-HEADER-TAIL:"), tailPayload...)
	if !bytes.Equal(got, want) {
		t.Fatalf("tunneled payload mismatch: got %d bytes, want %d bytes", len(got), len(want))
	}
	if err := <-serverErr; err != nil {
		t.Fatalf("mock proxy error: %v", err)
	}
}

func TestConnectDialerRejectsOversizedResponseHeaders(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		_, _ = http.ReadRequest(bufio.NewReader(conn))
		_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\n"))
		hugeLine := []byte("X-Flood: " + strings.Repeat("A", 4096) + "\r\n")
		for range 32 {
			if _, err := conn.Write(hugeLine); err != nil {
				return
			}
		}
	}()

	proxyURL, _ := url.Parse("http://" + ln.Addr().String())
	d, err := Dialer(proxyURL)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, err := d.DialContext(ctx, "tcp", "aistudio.google.com:443")
	if err == nil {
		_ = conn.Close()
		t.Fatal("expected DialContext to reject oversized CONNECT headers")
	}
}

func TestConnectDialerCancelledContextClosesConn(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	accepted := make(chan struct{})
	release := make(chan struct{})
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		close(accepted)
		<-release
	}()
	defer close(release)

	proxyURL, _ := url.Parse("http://" + ln.Addr().String())
	d, err := Dialer(proxyURL)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-accepted
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	conn, err := d.DialContext(ctx, "tcp", "aistudio.google.com:443")
	if err == nil {
		_ = conn.Close()
		t.Fatal("expected error on cancelled context during CONNECT")
	}
}
