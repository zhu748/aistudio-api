package proxybridge

import (
	"crypto/sha256"
	"encoding/json"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestBridgeConfigIncludesReadyFileAndParams(t *testing.T) {
	u, err := url.Parse("turns://user:secret@turn.example.com:5349?transport=tcp&realm=example&sni=turn.sni&ca=/tmp/ca.pem&insecure=1&mtu=1280")
	if err != nil {
		t.Fatal(err)
	}
	cfg := bridgeConfig(u, 18080, "/tmp/bridge-test.ready")
	if cfg["ready_file"] != "/tmp/bridge-test.ready" {
		t.Fatalf("expected ready_file in config, got %#v", cfg["ready_file"])
	}
	if cfg["scheme"] != "turns" || cfg["server"] != "turn.example.com" || cfg["server_port"] != 5349 {
		t.Fatalf("unexpected server config: %#v", cfg)
	}
	if cfg["username"] != "user" || cfg["password"] != "secret" {
		t.Fatalf("unexpected credentials: %#v", cfg)
	}
	if cfg["listen_port"] != 18080 || cfg["transport"] != "tcp" || cfg["realm"] != "example" ||
		cfg["tls_server_name"] != "turn.sni" || cfg["ca_file"] != "/tmp/ca.pem" || cfg["insecure"] != true || cfg["mtu"] != 1280 {
		t.Fatalf("unexpected optional fields: %#v", cfg)
	}
	// Verify JSON key matches proxybridge/main.go ("ready_file").
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		ReadyFile  string `json:"ready_file"`
		ListenPort int    `json:"listen_port"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.ReadyFile != "/tmp/bridge-test.ready" || decoded.ListenPort != 18080 {
		t.Fatalf("unexpected json decode: %+v", decoded)
	}
}

func TestNormalizeBridgeURIAndResolvePassthrough(t *testing.T) {
	if got := normalizeBridgeURI("turn:u:p@1.2.3.4:3478"); got != "turn://u:p@1.2.3.4:3478" {
		t.Fatalf("opaque turn normalize = %q", got)
	}
	if got := normalizeBridgeURI("turns:1.2.3.4:5349"); got != "turns://1.2.3.4:5349" {
		t.Fatalf("opaque turns normalize = %q", got)
	}
	if got := normalizeBridgeURI("sstp:u:p@vpn.example"); got != "sstp://u:p@vpn.example" {
		t.Fatalf("opaque sstp normalize = %q", got)
	}
	if got, err := Resolve("socks5h://127.0.0.1:1080"); err != nil || got != "socks5://127.0.0.1:1080" {
		t.Fatalf("socks5h Resolve = (%q, %v)", got, err)
	}
	if got, err := Resolve("http://127.0.0.1:7890"); err != nil || got != "http://127.0.0.1:7890" {
		t.Fatalf("http Resolve = (%q, %v)", got, err)
	}
}

func TestIdleMinutesRejectsInvalidValues(t *testing.T) {
	for _, tc := range []struct {
		env  string
		want float64
	}{
		{"", 30},
		{"0", 0},
		{"15.5", 15.5},
		{"-5", 30},
		{"NaN", 30},
		{"Inf", 30},
		{"+Inf", 30},
		{"-Inf", 30},
		{"abc", 30},
	} {
		t.Setenv("AISTUDIO_PROXY_BRIDGE_IDLE_MINUTES", tc.env)
		if got := idleMinutes(); got != tc.want {
			t.Errorf("idleMinutes(%q) = %v, want %v", tc.env, got, tc.want)
		}
	}
}

func TestSocksHandshakeHandlesFragmentedReply(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		buf := make([]byte, 3)
		_, _ = conn.Read(buf)
		// Send the 2-byte SOCKS5 reply across two writes to test io.ReadFull.
		_, _ = conn.Write([]byte{0x05})
		time.Sleep(15 * time.Millisecond)
		_, _ = conn.Write([]byte{0x00})
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	if !socksHandshake(port, time.Second) {
		t.Fatal("expected socksHandshake to succeed on fragmented 2-byte reply")
	}
}

func TestFindBinaryRejectsDirectoryAndNonExecutable(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AISTUDIO_PROXY_BRIDGE_BIN", dir)
	if isExecutableFile(dir) {
		t.Fatal("directory must not be treated as executable binary")
	}
	nonExec := filepath.Join(dir, "plain-file")
	if err := os.WriteFile(nonExec, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && isExecutableFile(nonExec) {
		t.Fatal("non-executable file must not be treated as executable on Unix")
	}
	execFile := filepath.Join(dir, "fake-bridge")
	if err := os.WriteFile(execFile, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AISTUDIO_PROXY_BRIDGE_BIN", execFile)
	if got := findBinary(); got != execFile {
		t.Fatalf("findBinary() = %q, want %q", got, execFile)
	}
}

func TestManagerURILockSerializesAndReleasesEntries(t *testing.T) {
	m := newManager()
	uri := "turn://alice:super-secret-pass@turn.example.com:3478"
	unlock := m.lockURI(uri, true)
	if m.uriLocks[sha256.Sum256([]byte(uri))] == nil {
		t.Fatal("URI lock must be keyed by its digest")
	}
	if duplicate := m.lockURI(uri, false); duplicate != nil {
		duplicate()
		t.Fatal("second operation acquired the same URI lock")
	}
	other := m.lockURI("turn://other.example.com:3478", false)
	if other == nil {
		t.Fatal("independent URI was blocked")
	}
	other()
	unlock()
	if len(m.uriLocks) != 0 {
		t.Fatalf("expected released URI locks to be removed, got %d", len(m.uriLocks))
	}
}

func TestProcessAliveForSelf(t *testing.T) {
	if !processAlive(os.Getpid()) {
		t.Fatal("expected current process pid to be alive")
	}
	if processAlive(0) || processAlive(-1) {
		t.Fatal("expected non-positive pid to be dead")
	}
}
