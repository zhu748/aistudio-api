package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/config"
)

func withCLIConfig(t *testing.T, raw string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AISTUDIO_CONFIG_FILE", path)
	config.Invalidate()
	t.Cleanup(config.Invalidate)
	return dir
}

func TestParseServerPort(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want int
	}{
		{[]string{"--port", "9123"}, 9123}, {[]string{"server", "--port", "9123"}, 9123},
		{[]string{"--port", "9123", "server"}, 9123}, {[]string{"server"}, -1},
		{[]string{"server", "--port", "0"}, 0}, {[]string{"--port=08080"}, 8080},
		{[]string{"--port=01234"}, 1234},
	} {
		if got, err := parseServerArgs(tc.args, io.Discard); err != nil || got != tc.want {
			t.Errorf("parseServerArgs(%v) = %d, %v; want %d", tc.args, got, err, tc.want)
		}
	}
	if _, err := parseServerArgs([]string{"--port=0", "server", "extra"}, io.Discard); err == nil || err.Error() != `unexpected argument "extra"` {
		t.Errorf("trailing argument: %v", err)
	}
	for _, args := range [][]string{{"server", "server"}, {"--port", "-1"}, {"--port", "65536"}} {
		var output strings.Builder
		if _, err := parseServerArgs(args, &output); err == nil || strings.Count(output.String(), err.Error()) != 1 {
			t.Errorf("parse %v: err %v, diagnostics %q", args, err, output.String())
		}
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
	dir := withCLIConfig(t, `account_presets:
  - id: preset_sys
    name: System Pool
    description: desc
    action: enable_all
    is_system: true
`)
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

func TestStartupDoesNotAccumulateSystemPresetsWithoutIDs(t *testing.T) {
	dir := withCLIConfig(t, `account_presets:
  - name: no id
  - id: 42
    name: not a string
  - id: fixture
    name: Stable
    account_ids: [a, null, b]
    target_groups: [first, second]
    target_tiers: [tier]
`)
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

func TestStartupUsesResolvedFileLoggingDirectory(t *testing.T) {
	dir := t.TempDir()
	logDir := filepath.Join(dir, "file-logs")
	withCLIConfig(t, "logging:\n  dump_to_file: true\n  dump_dir: "+strconv.Quote(logDir)+"\n")
	t.Setenv("AISTUDIO_DATA_DIR", dir)
	t.Setenv("AISTUDIO_DUMP_DIR", "   ")
	t.Setenv("AISTUDIO_DUMP_FILE", "true")
	t.Setenv("AISTUDIO_WEB_PASSWORD", "test-only")
	// Fail at bind, after opening local log sinks but before starting workers.
	l, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	err = run(l.Addr().(*net.TCPAddr).Port)
	if err == nil || !strings.Contains(err.Error(), "listen:") {
		t.Fatalf("expected bind failure, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(logDir, "aistudio.log")); err != nil {
		t.Fatal(err)
	}
}

// Closing the listener causes Serve to return before this handler exits.
func TestListenerFailureDrainsBeforeFinalizing(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(entered)
		<-release
		w.WriteHeader(http.StatusNoContent)
		close(finished)
	})}
	releaseHandler := sync.OnceFunc(func() { close(release) })
	srv.RegisterOnShutdown(releaseHandler)
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(l) }()
	defer srv.Close()
	defer releaseHandler()
	request := make(chan error, 1)
	go func() {
		resp, err := http.Get("http://" + l.Addr().String())
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent {
				err = errors.New(resp.Status)
			}
		}
		request <- err
	}()
	select {
	case <-entered:
	case err := <-request:
		t.Fatalf("request before handler entry: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("handler not entered")
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	began, drained := false, false
	err = waitAndDrainServer(t.Context(), srv, serveErr, func() { began = true }, func(context.Context) {
		select {
		case <-finished:
			drained = true
		default:
		}
	})
	if !errors.Is(err, net.ErrClosed) || !began || !drained {
		t.Fatalf("listener error = %v, cleanup started = %t, handler drained = %t", err, began, drained)
	}
	if err := <-request; err != nil {
		t.Fatal(err)
	}
}

// If cancellation wins the select, Serve may still report an independent
// listener failure. The command must join Serve rather than exit successfully.
func TestShutdownJoinsServeResult(t *testing.T) {
	for result, want := range map[error]error{net.ErrClosed: net.ErrClosed, http.ErrServerClosed: nil} {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		ch := make(chan error, 1)
		got := waitAndDrainServer(ctx, &http.Server{}, ch, func() { ch <- result }, func(context.Context) {})
		if !errors.Is(got, want) {
			t.Errorf("Serve returned %v during shutdown; command reported %v", result, got)
		}
	}
}

// A timed-out drain forcibly closes a live request; it is not a clean exit.
func TestShutdownReportsInterruptedRequest(t *testing.T) {
	entered := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(entered)
		<-r.Context().Done()
	}))
	defer srv.Close()
	done := make(chan error, 1)
	go func() {
		resp, err := srv.Client().Get(srv.URL)
		if resp != nil {
			resp.Body.Close()
		}
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("request before handler entry: %v", err)
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		serve := make(chan error, 1)
		err := waitAndDrainServer(ctx, srv.Config, serve, func() { serve <- http.ErrServerClosed }, func(context.Context) {})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("forced shutdown returned %v", err)
		}
	})
	if err := <-done; err == nil {
		t.Fatal("client request was not interrupted")
	}
}
