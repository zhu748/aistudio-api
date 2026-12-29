package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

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
		if !config.IsDisallowedKeepaliveHost(h) {
			t.Errorf("config.IsDisallowedKeepaliveHost(%q) = false, want true", h)
		}
	}
	if config.IsDisallowedPublicAddr(netip.MustParseAddr("8.8.8.8")) {
		t.Errorf("8.8.8.8 should be allowed")
	}
	if !config.IsDisallowedPublicAddr(netip.MustParseAddr("198.18.0.1")) {
		t.Errorf("benchmarking prefix 198.18.0.1 should be blocked")
	}

	if _, ok := config.ValidateKeepaliveURL("https://user:pass@example.com/healthz", false); ok {
		t.Errorf("keepalive URL with userinfo should be rejected")
	}
	if _, ok := config.ValidateKeepaliveURL("https://example.com/healthz", false); !ok {
		t.Errorf("normal https keepalive URL should be accepted")
	}
}

func TestKeepaliveRunnerStopsCleanly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	kr := newKeepaliveRunner(ctx)
	kr.Reconfigure(server.URL+"/first", 60, true)
	kr.Reconfigure(server.URL+"/second", 60, true)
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

func TestKeepaliveMetadataBlockedEvenWithAllowPrivateAndImmediatePing(t *testing.T) {
	for _, h := range []string{"metadata.goog", "metadata.google.internal", "169.254.169.254"} {
		if !config.IsDisallowedKeepaliveHostWithPolicy(h, true) {
			t.Fatalf("expected metadata host %q to stay blocked when allowPrivate=true", h)
		}
	}
	if config.IsDisallowedKeepaliveHostWithPolicy("127.0.0.1", true) {
		t.Fatalf("expected loopback to be allowed when allowPrivate=true")
	}
	for _, tc := range []struct {
		name     string
		interval time.Duration
		hits     int
	}{
		{"immediate", time.Hour, 1},
		{"body-read-and-reuse", time.Millisecond, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hit := make(chan string, tc.hits)
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, "fixture response")
				select {
				case hit <- r.RemoteAddr:
				default:
				}
			}))
			defer ts.Close()

			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() {
				defer close(done)
				keepaliveLoop(ctx, ts.URL, tc.interval, true)
			}()
			defer func() {
				cancel()
				<-done
			}()
			var remote string
			for range tc.hits {
				select {
				case addr := <-hit:
					// HTTP/1 can reuse the connection only after the previous
					// response body is consumed. Don't cancel at first receipt.
					if remote != "" && addr != remote {
						t.Fatalf("keepalive did not reuse its connection: %s vs %s", addr, remote)
					}
					remote = addr
				case <-time.After(2 * time.Second):
					t.Fatal("expected keepalive ping")
				}
			}
		})
	}
}

func TestEnsureAuthConfiguredGeneratesEphemeralPassword(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("api_keys: []\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	t.Setenv("AISTUDIO_CONFIG_FILE", cfgPath)
	config.Invalidate()
	t.Cleanup(config.Invalidate)

	s := &config.Settings{AllowNoAuth: false}
	ensureAuthConfigured(s)
	if len(s.WebPassword) < 12 {
		t.Fatalf("expected generated ephemeral WebPassword, got %q", s.WebPassword)
	}
	sOpen := &config.Settings{AllowNoAuth: true}
	ensureAuthConfigured(sOpen)
	if sOpen.WebPassword != "" {
		t.Fatalf("expected open mode with AllowNoAuth=true not to generate WebPassword, got %q", sOpen.WebPassword)
	}
}

func TestStartupDoesNotAccumulateSystemPresetsWithoutIDs(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	const raw = `account_presets:
  - name: no id
  - id: 42
    name: not a string
  - id: fixture
    name: Stable
    account_ids: [a, null, b]
    target_groups: [first, second]
    target_tiers: [tier]
`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AISTUDIO_CONFIG_FILE", path)
	config.Invalidate()
	t.Cleanup(config.Invalidate)
	var presets []accounts.Preset
	for range 2 {
		store, err := accounts.NewStore(filepath.Join(dir, "accounts"))
		if err != nil {
			t.Fatal(err)
		}
		loadConfigPresets(store)
		presets = store.Presets()
	}
	if len(presets) != 1 || presets[0].ID != "fixture" || !presets[0].IsSystem ||
		!slices.Equal(presets[0].AccountIDs, []string{"a", "b"}) ||
		!slices.Equal(presets[0].TargetGroups, []string{"first", "second"}) ||
		!slices.Equal(presets[0].TargetTiers, []string{"tier"}) {
		t.Fatalf("after two starts, expected only the stable template: %+v", presets)
	}
}
