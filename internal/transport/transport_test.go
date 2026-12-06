package transport

import (
	"bytes"
	"context"
	"encoding/base64"
	"testing"
)

func TestDefaultHeadersExtBinProtobufEncoded(t *testing.T) {
	headers := DefaultHeaders("0", "")
	val := headers["X-Goog-Ext-519733851-Bin"]
	raw, err := base64.StdEncoding.DecodeString(val)
	if err != nil {
		t.Fatalf("base64 decode failed: %v", err)
	}
	if !bytes.HasPrefix(raw, ext519733851Prefix) || !bytes.HasSuffix(raw, ext519733851Suffix) {
		t.Fatalf("X-Goog-Ext-519733851-Bin decoded to unexpected bytes: %x", raw)
	}
	// Must contain binary protobuf bytes (not ASCII hex).
	if len(raw) != len(ext519733851Prefix)+2+len(ext519733851Suffix) {
		t.Fatalf("unexpected decoded length %d (ASCII hex bug?)", len(raw))
	}
}

func TestNormalizeProxyURLPreservesBridgeURIs(t *testing.T) {
	cases := []string{
		"turn:user:pass@relay.example.com:3478?transport=tcp",
		"turns:relay.example.com:5349",
		"sstp:vpn.example.com:443",
		"socks5://127.0.0.1:1080",
	}
	for _, tc := range cases {
		if got := NormalizeProxyURL(tc); got != tc {
			t.Fatalf("NormalizeProxyURL(%q) = %q, want unchanged", tc, got)
		}
	}
	if got := NormalizeProxyURL("127.0.0.1:8080:u:p"); got != "http://u:p@127.0.0.1:8080" {
		t.Fatalf("curl-style proxy = %q", got)
	}
}

func TestManagerFailClosedOnInvalidProxy(t *testing.T) {
	m := NewManager()
	defer m.CloseIdleConnections()
	_, err := m.Do(context.Background(), RequestOptions{
		URL:   "http://127.0.0.1:1/unreachable",
		Proxy: "://invalid-proxy-url",
	})
	if err == nil {
		t.Fatalf("expected error on invalid proxy URL")
	}
}
