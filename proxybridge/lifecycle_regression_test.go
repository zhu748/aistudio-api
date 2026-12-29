package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type queuedListener struct {
	pending []net.Conn
	drained chan struct{}
	closed  chan struct{}
	once    sync.Once
}

func (l *queuedListener) Accept() (net.Conn, error) {
	if len(l.pending) != 0 {
		conn := l.pending[0]
		l.pending = l.pending[1:]
		return conn, nil
	}
	close(l.drained)
	<-l.closed
	return nil, net.ErrClosed
}

func (l *queuedListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *queuedListener) Addr() net.Addr { return nil }

func TestServeSOCKSStopsSaturatedConnections(t *testing.T) {
	for _, cancelParent := range []bool{false, true} {
		t.Run(map[bool]string{true: "shutdown", false: "listener failure"}[cancelParent], func(t *testing.T) {
			listener := &queuedListener{drained: make(chan struct{}), closed: make(chan struct{})}
			// Fill the worker pool and leave one overloaded connection stuck in
			// its greeting read. No real network, and no target dial is needed.
			for range 129 {
				worker, peer := net.Pipe()
				listener.pending = append(listener.pending, worker)
				t.Cleanup(func() { worker.Close(); peer.Close() })
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			defer listener.Close()
			done := make(chan error, 1)
			go func() {
				done <- serveSOCKS(ctx, listener, func(context.Context, string) (net.Conn, error) {
					return nil, errors.New("unexpected dial")
				})
			}()
			select {
			case <-listener.drained:
			case <-time.After(2 * time.Second):
				t.Fatal("accept loop did not start all connections")
			}
			if cancelParent {
				cancel()
			} else {
				listener.Close()
			}
			select {
			case err := <-done:
				if (cancelParent && err != nil) || (!cancelParent && (err == nil || err.Error() != "accept_failed")) {
					t.Fatalf("serveSOCKS returned %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("shutdown waited for the overloaded connection's greeting deadline")
			}
		})
	}
}

func TestRunRejectsTrailingAndOversizedConfig(t *testing.T) {
	occupied, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	raw, err := json.Marshal(config{
		Scheme: "fixture", Server: "fixture.invalid", Port: 1,
		ListenPort: occupied.Addr().(*net.TCPAddr).Port,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"\n{}", "\nnot-json", strings.Repeat(" ", 65537)} {
		path := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(path, append(append([]byte(nil), raw...), suffix...), 0600); err != nil {
			t.Fatal(err)
		}
		if err := run(path); err == nil || err.Error() != "invalid_config" {
			t.Fatalf("malformed config with %d trailing bytes reached listener: %v", len(suffix), err)
		}
	}
}

type readFailureConn struct{ net.Conn }

func (c readFailureConn) Read([]byte) (int, error) {
	return 0, errors.New("fixture read failure")
}

type halfCloseRecorder struct {
	net.Conn
	called chan struct{}
}

func (c halfCloseRecorder) CloseWrite() error {
	close(c.called)
	return nil
}

func TestRelayDoesNotHalfCloseAfterReadError(t *testing.T) {
	a, aPeer := net.Pipe()
	b, bPeer := net.Pipe()
	defer aPeer.Close()
	defer bPeer.Close()
	called := make(chan struct{})
	done := make(chan struct{})
	go func() {
		relay(readFailureConn{a}, halfCloseRecorder{b, called})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("relay did not terminate after a read failure")
	}
	select {
	case <-called:
		t.Fatal("relay tried a graceful write shutdown despite the failed copy")
	default:
	}
}
