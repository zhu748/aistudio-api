package aistudio

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestParseResolvNameserversAndDetection(t *testing.T) {
	tmp := t.TempDir()
	confPath := filepath.Join(tmp, "resolv.conf")
	content := "# comment\nnameserver 127.0.0.1\nnameserver ::1\nnameserver 8.8.8.8\nnameserver 1.1.1.1\n"
	if err := os.WriteFile(confPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if !resolvConfHasNameserver(confPath) {
		t.Fatal("expected resolvConfHasNameserver to return true")
	}
	servers := parseResolvNameservers(confPath)
	if len(servers) != 2 || servers[0] != "8.8.8.8:53" || servers[1] != "1.1.1.1:53" {
		t.Fatalf("unexpected parsed nameservers (loopback must be excluded): %v", servers)
	}
	if resolvConfHasNameserver(filepath.Join(tmp, "missing.conf")) {
		t.Fatal("expected missing resolv.conf to return false")
	}
}

func TestFallbackDNSDialerRotatesAndFailsOver(t *testing.T) {
	servers := []string{"8.8.8.8:53", "1.1.1.1:53", "223.5.5.5:53"}
	var dialed []string
	dial := newFallbackDNSDialer(servers, func(_ context.Context, _ string, addr string) (net.Conn, error) {
		dialed = append(dialed, addr)
		c1, c2 := net.Pipe()
		_ = c2.Close()
		return c1, nil
	})
	for range 4 {
		conn, err := dial(context.Background(), "udp", "ignored:53")
		if err != nil {
			t.Fatalf("unexpected dial error: %v", err)
		}
		_ = conn.Close()
	}
	want := []string{"8.8.8.8:53", "1.1.1.1:53", "223.5.5.5:53", "8.8.8.8:53"}
	if len(dialed) != len(want) {
		t.Fatalf("dialed %v, want %v", dialed, want)
	}
	for i := range want {
		if dialed[i] != want[i] {
			t.Fatalf("attempt %d dialed %q, want %q (all=%v)", i, dialed[i], want[i], dialed)
		}
	}

	// Verify single-call failover when first chosen server returns dial error
	var tried []string
	failoverDial := newFallbackDNSDialer(servers, func(_ context.Context, _ string, addr string) (net.Conn, error) {
		tried = append(tried, addr)
		if addr == "8.8.8.8:53" {
			return nil, errors.New("unreachable")
		}
		c1, c2 := net.Pipe()
		_ = c2.Close()
		return c1, nil
	})
	conn, err := failoverDial(context.Background(), "tcp", "ignored:53")
	if err != nil {
		t.Fatalf("expected failover to succeed, got %v", err)
	}
	_ = conn.Close()
	if len(tried) != 2 || tried[0] != "8.8.8.8:53" || tried[1] != "1.1.1.1:53" {
		t.Fatalf("unexpected failover sequence: %v", tried)
	}
}
