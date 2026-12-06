package main

import (
	"context"
	"io"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/config"
)

func TestParseServerPort(t *testing.T) {
	for _, args := range [][]string{{"--port", "9123"}, {"server", "--port", "9123"}, {"--port", "9123", "server"}} {
		port, err := parseServerArgs(args, io.Discard)
		if err != nil || port != 9123 {
			t.Fatalf("parseServerArgs(%v) = %d, %v", args, port, err)
		}
	}
	if _, err := parseServerArgs([]string{"server", "--port", "65536"}, io.Discard); err == nil {
		t.Fatal("accepted a port outside the TCP range")
	}
}

func TestKeepaliveSSRFAndURLValidation(t *testing.T) {
	blockedHosts := []string{
		"",
		"localhost",
		"localhost.",
		"sub.localhost",
		"service.local",
		"meta.internal.",
		"127.0.0.1",
		"169.254.169.254",
		"100.64.0.1",
		"10.0.0.1",
		"192.168.1.1",
		"255.255.255.255",
		"::1",
		"64:ff9b::1.2.3.4",
		"2001:db8::1",
		"fe80::1",
	}
	for _, h := range blockedHosts {
		if !isDisallowedKeepaliveHost(h) {
			t.Errorf("isDisallowedKeepaliveHost(%q) = false, want true", h)
		}
	}
	if isDisallowedKeepaliveAddr(netip.MustParseAddr("8.8.8.8")) {
		t.Errorf("8.8.8.8 should be allowed")
	}
	if !isDisallowedKeepaliveAddr(netip.MustParseAddr("198.18.0.1")) {
		t.Errorf("benchmarking prefix 198.18.0.1 should be blocked")
	}

	uWithUser, _ := url.Parse("https://user:pass@example.com/healthz")
	if validateKeepaliveURL(uWithUser) {
		t.Errorf("keepalive URL with userinfo should be rejected")
	}
	uValid, _ := url.Parse("https://example.com/healthz")
	if !validateKeepaliveURL(uValid) {
		t.Errorf("normal https keepalive URL should be accepted")
	}
}

func TestKeepaliveRunnerStopsCleanly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	kr := newKeepaliveRunner(ctx)
	kr.Reconfigure("https://example.com/healthz", 60, false)
	kr.Reconfigure("https://example.org/healthz", 60, false)
	kr.Stop()
}

func TestLoadConfigPresetsSkipsUnchangedSystemPresets(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	yamlContent := `account_presets:
  - id: preset_sys
    name: System Pool
    description: desc
    action: enable_all
    is_system: true
`
	if err := os.WriteFile(cfgPath, []byte(yamlContent), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	t.Setenv("AISTUDIO_CONFIG_FILE", cfgPath)
	config.Invalidate()
	t.Cleanup(config.Invalidate)

	store, err := accounts.NewStore(filepath.Join(dir, "accounts"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	loadConfigPresets(store)
	first, ok := store.GetPreset("preset_sys")
	if !ok {
		t.Fatalf("expected preset_sys to be saved")
	}
	presetsFile := filepath.Join(dir, "accounts", "presets.json")
	info1, err := os.Stat(presetsFile)
	if err != nil {
		t.Fatalf("Stat presets.json: %v", err)
	}
	loadConfigPresets(store)
	info2, err := os.Stat(presetsFile)
	if err != nil {
		t.Fatalf("Stat presets.json after reload: %v", err)
	}
	second, ok := store.GetPreset("preset_sys")
	if !ok || first.UpdatedAt != second.UpdatedAt || !info1.ModTime().Equal(info2.ModTime()) {
		t.Fatalf("loadConfigPresets rewrote unchanged system preset on startup")
	}
}
