package waa

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"aistudioapi/internal/transport"
)

// Daemon manages a local waa-signer child process.
type Daemon struct {
	mu        sync.Mutex
	cmd       *exec.Cmd
	done      chan struct{}
	binary    string
	listen    string
	closed    bool
	starting  bool
	startDone chan struct{}
	startErr  error
}

var defaultDaemon = &Daemon{}

// EnsureSignerReady starts a local signer when needed.
func EnsureSignerReady(serverURL, proxy string) error {
	return EnsureSignerReadyContext(context.Background(), serverURL, proxy)
}

// EnsureSignerReadyContext starts a local signer when needed, honoring ctx cancellation.
func EnsureSignerReadyContext(ctx context.Context, serverURL, proxy string) error {
	return defaultDaemon.ensure(ctx, serverURL, proxy)
}

// StopSignerDaemon stops the managed signer process and prevents further spawns.
func StopSignerDaemon() { defaultDaemon.stopAndClose() }

// IsRunning reports whether a managed process is alive.
func IsRunning() bool { return defaultDaemon.alive() }

func (d *Daemon) alive() bool {
	d.mu.Lock()
	cmd := d.cmd
	done := d.done
	d.mu.Unlock()
	if cmd == nil || cmd.Process == nil || done == nil {
		return false
	}
	select {
	case <-done:
		return false
	default:
		return true
	}
}

func (d *Daemon) ensure(ctx context.Context, serverURL, proxy string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if healthyContext(ctx, serverURL) {
		return nil
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return fmt.Errorf("signer daemon is shutting down")
	}
	if d.starting && d.startDone != nil {
		wait := d.startDone
		d.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return ctx.Err()
		}
		if healthyContext(ctx, serverURL) {
			return nil
		}
		d.mu.Lock()
		err := d.startErr
		d.mu.Unlock()
		if err != nil {
			return err
		}
		return fmt.Errorf("signer failed to start")
	}
	d.starting = true
	startDone := make(chan struct{})
	d.startDone = startDone
	d.startErr = nil
	d.mu.Unlock()

	err := d.startLocked(ctx, serverURL, proxy)

	d.mu.Lock()
	d.startErr = err
	d.starting = false
	d.startDone = nil
	d.mu.Unlock()
	close(startDone)
	return err
}

func (d *Daemon) startLocked(ctx context.Context, serverURL, proxy string) error {
	if healthyContext(ctx, serverURL) {
		return nil
	}
	listen := listenAddr(serverURL)
	// If we already own a managed process (either hung on the same port or on
	// an old port), stop it cleanly before attempting to spawn a fresh one.
	if d.alive() {
		d.stopProcessOnly()
	}
	bin := findBinary()
	if bin == "" {
		return fmt.Errorf("waa-signer binary not found; start it manually or configure a remote signer")
	}
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return err
	}
	if portOpen(host, port) {
		return fmt.Errorf("port %s is open but the signer health check failed", listen)
	}
	args := []string{"-listen", listen}
	if strings.TrimSpace(proxy) == "" {
		// Explicitly pass empty -proxy so waa-signer does not auto-probe 7890/10808.
		args = append(args, "-proxy", "")
	}
	cmd := exec.Command(bin, args...)
	if dir := resolveWorkingDir(bin); dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = buildSignerEnv(os.Environ(), listen, strings.TrimSpace(proxy), strings.TrimSpace(os.Getenv("AISTUDIO_SIGNER_SECRET")))
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return fmt.Errorf("signer daemon is shutting down")
	}
	d.mu.Unlock()
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		terminateProcess(cmd, done)
		return fmt.Errorf("signer daemon is shutting down")
	}
	d.cmd = cmd
	d.done = done
	d.binary = bin
	d.listen = listen
	d.mu.Unlock()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if healthyContext(ctx, serverURL) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-done:
			return fmt.Errorf("signer exited prematurely during startup")
		case <-time.After(100 * time.Millisecond):
		}
	}
	d.stopProcessOnly()
	return fmt.Errorf("signer did not become healthy within 10s")
}

func resolveWorkingDir(absBin string) string {
	parent := filepath.Dir(absBin)
	grand := filepath.Dir(parent)
	if filepath.Base(parent) == "bin" && grand != "" && grand != "/" && grand != "/usr" && grand != "/usr/local" {
		if info, err := os.Stat(grand); err == nil && info.IsDir() {
			return grand
		}
	}
	return parent
}

// buildSignerEnv strips inherited proxy/listen/secret env vars to avoid
// duplicate keys (first occurrence wins on Unix) and leaking turn:// or raw
// parent proxy vars to waa-signer, passing proxy via AISTUDIO_PROXY instead of
// CLI args so credentials never appear in /proc/<pid>/cmdline.
func buildSignerEnv(baseEnv []string, listen, proxy, secret string) []string {
	stripped := map[string]bool{
		"LISTEN_ADDR":          true,
		"SIGNER_SHARED_SECRET": true,
		"AISTUDIO_PROXY":       true,
		"HTTP_PROXY":           true,
		"HTTPS_PROXY":          true,
		"ALL_PROXY":            true,
		"http_proxy":           true,
		"https_proxy":          true,
		"all_proxy":            true,
	}
	out := make([]string, 0, len(baseEnv)+3)
	for _, kv := range baseEnv {
		key := kv
		if idx := strings.IndexByte(kv, '='); idx >= 0 {
			key = kv[:idx]
		}
		if stripped[key] || stripped[strings.ToUpper(key)] {
			continue
		}
		out = append(out, kv)
	}
	out = append(out, "LISTEN_ADDR="+listen)
	if proxy != "" {
		out = append(out, "AISTUDIO_PROXY="+proxy)
	}
	if secret != "" {
		out = append(out, "SIGNER_SHARED_SECRET="+secret)
	}
	return out
}

func (d *Daemon) stopAndClose() {
	d.mu.Lock()
	d.closed = true
	cmd := d.cmd
	done := d.done
	d.cmd = nil
	d.done = nil
	d.mu.Unlock()
	terminateProcess(cmd, done)
}

func (d *Daemon) stopProcessOnly() {
	d.mu.Lock()
	cmd := d.cmd
	done := d.done
	d.cmd = nil
	d.done = nil
	d.mu.Unlock()
	terminateProcess(cmd, done)
}

func terminateProcess(cmd *exec.Cmd, done chan struct{}) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	if done != nil {
		select {
		case <-done:
			return
		default:
		}
	}
	_ = cmd.Process.Signal(os.Interrupt)
	if done == nil {
		_ = cmd.Process.Kill()
		return
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		select {
		case <-done:
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func listenAddr(serverURL string) string {
	host := "127.0.0.1"
	port := "8081"
	if u, err := url.Parse(serverURL); err == nil && u.Host != "" {
		if h := u.Hostname(); h != "" {
			host = h
		}
		if p := u.Port(); p != "" {
			if n, err := strconv.Atoi(p); err == nil && n > 0 {
				port = strconv.Itoa(n)
			}
		}
	}
	if host == "0.0.0.0" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

var (
	localHealthClient = &http.Client{
		Timeout:   2 * time.Second,
		Transport: &http.Transport{Proxy: nil, MaxIdleConns: 4, IdleConnTimeout: 30 * time.Second},
	}
	remoteHealthClient = &http.Client{
		Timeout:   2 * time.Second,
		Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, MaxIdleConns: 4, IdleConnTimeout: 30 * time.Second},
	}
)

// HealthCheck probes <serverURL>/health using a loopback-safe HTTP client.
func HealthCheck(ctx context.Context, serverURL string) bool {
	if strings.TrimSpace(serverURL) == "" {
		return false
	}
	client := remoteHealthClient
	if transport.IsLocalhost(hostOf(serverURL)) {
		client = localHealthClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(serverURL, "/")+"/health", nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func healthy(serverURL string) bool {
	return healthyContext(context.Background(), serverURL)
}

func healthyContext(parent context.Context, serverURL string) bool {
	if parent.Err() != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(parent, 500*time.Millisecond)
	defer cancel()
	return HealthCheck(ctx, serverURL)
}

func portOpen(host, port string) bool {
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, port), 100*time.Millisecond)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

func isSignerExecutable(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	if runtime.GOOS != "windows" && info.Mode()&0o111 == 0 {
		return false
	}
	return true
}

func findBinary() string {
	if v := strings.TrimSpace(os.Getenv("AISTUDIO_WAA_SIGNER_BIN")); v != "" {
		if isSignerExecutable(v) {
			if abs, err := filepath.Abs(v); err == nil {
				return abs
			}
			return v
		}
	}
	binName := "waa-signer"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	var candidates []string
	if exe, err := os.Executable(); err == nil && exe != "" {
		exeDir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(exeDir, "waa-signer", "bin", binName),
			filepath.Join(exeDir, "bin", binName),
			filepath.Join(exeDir, binName),
		)
	}
	candidates = append(candidates,
		filepath.Join("bin", binName),
		filepath.Join("waa-signer", "bin", binName),
	)
	if runtime.GOOS != "windows" {
		candidates = append(candidates,
			filepath.Join("/app/waa-signer/bin", binName),
			filepath.Join("/usr/local/bin", binName),
		)
	}
	for _, c := range candidates {
		if isSignerExecutable(c) {
			if abs, err := filepath.Abs(c); err == nil {
				return abs
			}
			return c
		}
	}
	if p, err := exec.LookPath(binName); err == nil && isSignerExecutable(p) {
		if abs, err := filepath.Abs(p); err == nil {
			return abs
		}
		return p
	}
	return ""
}
