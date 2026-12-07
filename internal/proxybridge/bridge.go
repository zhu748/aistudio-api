// Package proxybridge spawns and supervises TURN/SSTP → SOCKS5 bridge
// subprocesses, keyed by proxy URI.
//
// Ported from the Python implementation (infrastructure/proxy_bridge.py):
// per-URI launch locks (different proxies never block each other), stale-port
// preference on crash restart, a controlled startup-error-code contract with
// Chinese hints, 0600 credential config files that are deleted immediately
// after launch, per-instance log files (kept for live instances, discarded on
// failed launches), idle reaping and orphan-file sweeping.
package proxybridge

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"aistudioapi/internal/logging"
)

// bridgeError carries a user-facing failure; retryNewPort marks the
// listen_failed code where relaunching on a different port is worth one retry.
type bridgeError struct {
	msg          string
	retryNewPort bool
}

func (e *bridgeError) Error() string { return e.msg }

// startupErrorHints maps every code the bridge binary can emit during startup
// (before the ready file is written) to its Chinese hint.
// ⚠️ Cross-process contract (kept in sync with proxybridge/main.go): adding or
// renaming a startup code without updating this map silently degrades it to
// the generic message.
var startupErrorHints = map[string]string{
	"ca_read_failed":                                           "无法读取 CA 证书文件",
	"ca_invalid_pem":                                           "CA 文件不是有效的 PEM 证书",
	"ca_setenv_failed":                                         "无法设置 CA 环境变量（路径含非法字符）",
	"config_read_failed":                                       "无法读取转换器配置文件",
	"server_connect_failed":                                    "无法连接代理服务器（TCP 层）",
	"server_tls_failed_check_ca_sni":                           "代理服务器 TLS 握手失败（检查 CA 证书与 SNI）",
	"server_transport_unsupported":                             "代理服务器连接返回非 TCP 传输",
	"sstp_custom_ca_requires_linux":                            "SSTP 自定义 CA 当前需要 Linux",
	"sstp_auth_failed_requires_mschapv2":                       "SSTP 认证失败，需正确的 MS-CHAPv2 账号密码",
	"sstp_handshake_failed_check_tls_credentials_and_mschapv2": "SSTP TLS / PPP 握手失败",
	"sstp_handshake_timeout":                                   "SSTP 握手超时（TCP / TLS / PPP 共 30 秒预算）",
	"sstp_ipv4_address_missing":                                "SSTP 服务器未分配可用的 IPv4 地址",
	"sstp_network_stack_failed":                                "SSTP 用户态网络栈初始化失败",
	"sstp_packet_bridge_failed":                                "SSTP 虚拟网卡桥接初始化失败（内核不支持或资源不足）",
	"turn_probe_failed_check_server":                           "TURN 服务器探测失败：连接或分配请求无响应",
	"unsupported_protocol":                                     "不支持的代理协议（仅 TURN / TURNS / SSTP）",
	"listen_failed":                                            "本地端口绑定失败",
	"ready_write_failed":                                       "无法写入转换器就绪标记",
	"invalid_config":                                           "转换器配置无效",
}

// instance describes one running bridge subprocess.
type instance struct {
	uri       string
	port      int
	socks     string
	cmd       *exec.Cmd
	done      chan struct{} // closed when cmd.Wait returns
	logPath   string
	startedAt time.Time
	lastUse   time.Time
}

func (i *instance) alive() bool {
	if i == nil || i.cmd == nil || i.done == nil {
		return false
	}
	select {
	case <-i.done:
		return false
	default:
		return true
	}
}

// Manager owns bridge subprocesses keyed by URI.
type Manager struct {
	mu         sync.Mutex
	uriLocks   map[[sha256.Size]byte]*uriLock
	instances  map[string]*instance
	closed     bool
	closeCh    chan struct{}
	lastSweep  time.Time
	stopReaper chan struct{}
	launchWG   sync.WaitGroup
}

type uriLock struct {
	mu   sync.Mutex
	refs int // holders and waiters, guarded by Manager.mu
}

func newManager() *Manager {
	return &Manager{
		uriLocks:  map[[sha256.Size]byte]*uriLock{},
		instances: map[string]*instance{},
		closeCh:   make(chan struct{}),
	}
}

var defaultManager = newManager()

// normalizeBridgeURI converts RFC 7065 opaque forms like turn:user:pass@host:3478
// into hierarchical URLs turn://user:pass@host:3478.
func normalizeBridgeURI(raw string) string {
	lower := strings.ToLower(raw)
	for _, scheme := range []string{"turns:", "turn:", "sstp:"} {
		if strings.HasPrefix(lower, scheme) && !strings.HasPrefix(lower, scheme+"//") {
			return scheme + "//" + raw[len(scheme):]
		}
	}
	return raw
}

func hasControlChar(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func hasSpaceOrReservedHostChar(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) || strings.ContainsRune("%/@?#\\", r) {
			return true
		}
	}
	return false
}

func hasInvalidPercentEscape(s string) bool {
	isHex := func(b byte) bool {
		return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
	}
	for i := 0; i < len(s); i++ {
		if s[i] == '%' {
			if i+2 >= len(s) || !isHex(s[i+1]) || !isHex(s[i+2]) {
				return true
			}
			i += 2
		}
	}
	return false
}

// parseAndValidateBridgeURI strictly validates TURN/TURNS/SSTP proxy URIs before
// lock acquisition or subprocess launch without leaking credentials in errors.
func parseAndValidateBridgeURI(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || hasControlChar(trimmed) || hasInvalidPercentEscape(trimmed) {
		return nil, &bridgeError{msg: "TURN / SSTP 地址无效，请检查主机、端口、凭据编码和重复参数。"}
	}
	uri := normalizeBridgeURI(trimmed)
	u, err := url.Parse(uri)
	if err != nil {
		return nil, &bridgeError{msg: "TURN / SSTP 地址无效，请检查主机、端口、凭据编码和重复参数。"}
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "turn" && scheme != "turns" && scheme != "sstp" {
		return nil, &bridgeError{msg: "不支持的代理协议（仅 TURN / TURNS / SSTP）"}
	}
	host := u.Hostname()
	if host == "" || (u.Path != "" && u.Path != "/") || hasSpaceOrReservedHostChar(host) || hasControlChar(host) {
		return nil, &bridgeError{msg: "TURN / SSTP 地址无效，请检查主机、端口、凭据编码和重复参数。"}
	}
	if p := u.Port(); p != "" {
		port, err := strconv.Atoi(p)
		if err != nil || port < 1 || port > 65535 {
			return nil, &bridgeError{msg: "TURN / SSTP 代理端口必须在 1–65535 之间。"}
		}
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, &bridgeError{msg: "TURN / SSTP 地址无效，请检查主机、端口、凭据编码和重复参数。"}
	}
	for k, vals := range q {
		if len(vals) != 1 || hasControlChar(k) || hasControlChar(vals[0]) {
			return nil, &bridgeError{msg: "TURN / SSTP 地址无效，请检查主机、端口、凭据编码和重复参数。"}
		}
	}
	var username, password string
	hasUserInfo := false
	if u.User != nil {
		username = u.User.Username()
		var hasPass bool
		password, hasPass = u.User.Password()
		hasUserInfo = username != "" || hasPass
	}
	if hasControlChar(username) || hasControlChar(password) || hasControlChar(u.Fragment) {
		return nil, &bridgeError{msg: "TURN / SSTP 地址无效，请检查主机、端口、凭据编码和重复参数。"}
	}
	_, hasQueryUser := q["username"]
	_, hasQueryPass := q["password"]
	if hasUserInfo && (hasQueryUser || hasQueryPass) {
		return nil, &bridgeError{msg: "TURN / SSTP 地址不能同时在 userinfo 与 query 中重复提供凭据。"}
	}
	if username == "" {
		username = q.Get("username")
	}
	if password == "" {
		password = q.Get("password")
	}
	if scheme == "sstp" && (username == "" || password == "") {
		return nil, &bridgeError{msg: "SSTP 需要同时填写用户名和密码；链接内的特殊字符须进行 URL 编码。"}
	}
	allowed := map[string]bool{"username": true, "password": true}
	switch scheme {
	case "turn":
		allowed["transport"], allowed["realm"] = true, true
	case "turns":
		allowed["transport"], allowed["realm"], allowed["sni"], allowed["ca"], allowed["insecure"] = true, true, true, true, true
	case "sstp":
		allowed["sni"], allowed["ca"], allowed["insecure"], allowed["mtu"] = true, true, true, true
	}
	for k := range q {
		if !allowed[k] {
			return nil, &bridgeError{msg: fmt.Sprintf("%s 代理包含不支持的高级参数：%s", strings.ToUpper(scheme), k)}
		}
	}
	if v, ok := q["transport"]; ok && strings.ToLower(v[0]) != "tcp" {
		return nil, &bridgeError{msg: "TURN 代理仅支持 RFC 6062 TCP 中继，transport 必须为 tcp。"}
	}
	if v, ok := q["insecure"]; ok {
		switch strings.ToLower(v[0]) {
		case "0", "1", "false", "true":
		default:
			return nil, &bridgeError{msg: "insecure 必须是 true / false 或 1 / 0。"}
		}
	}
	if v, ok := q["sni"]; ok {
		if v[0] == "" || hasSpaceOrReservedHostChar(v[0]) {
			return nil, &bridgeError{msg: "证书名称（SNI）必须是有效的主机名或 IP。"}
		}
	}
	if v, ok := q["mtu"]; ok {
		mtu, err := strconv.Atoi(v[0])
		if err != nil || mtu < 576 || mtu > 1400 {
			return nil, &bridgeError{msg: "SSTP MTU 必须是 576–1400 的整数。"}
		}
	}
	return u, nil
}

// DataDir returns the bridge state directory (AISTUDIO_DATA_DIR or "data",
// plus "proxy-bridge"; never /tmp — Termux has none). 0700: configs hold
// node credentials.
func DataDir() string {
	base := strings.TrimSpace(os.Getenv("AISTUDIO_DATA_DIR"))
	if base == "" {
		base = "data"
	}
	return filepath.Join(base, "proxy-bridge")
}

// lockURI serializes launches and reaping for a URI without retaining locks
// or raw credentials after the last operation completes.
func (m *Manager) lockURI(uri string, wait bool) func() {
	key := sha256.Sum256([]byte(uri))
	m.mu.Lock()
	if m.uriLocks == nil {
		m.uriLocks = map[[sha256.Size]byte]*uriLock{}
	}
	lock := m.uriLocks[key]
	if lock == nil {
		lock = &uriLock{}
		m.uriLocks[key] = lock
	}
	lock.refs++
	m.mu.Unlock()

	if wait {
		lock.mu.Lock()
	} else if !lock.mu.TryLock() {
		m.releaseURILock(key, lock)
		return nil
	}
	return func() {
		lock.mu.Unlock()
		m.releaseURILock(key, lock)
	}
}

func (m *Manager) releaseURILock(key [sha256.Size]byte, lock *uriLock) {
	m.mu.Lock()
	defer m.mu.Unlock()
	lock.refs--
	if lock.refs == 0 {
		delete(m.uriLocks, key)
	}
}

func (m *Manager) shutdownSignal() (<-chan struct{}, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, true
	}
	if m.closeCh == nil {
		m.closeCh = make(chan struct{})
	}
	return m.closeCh, false
}

// Resolve returns a SOCKS5 URL for a proxy URI, spawning a bridge for
// turn/turns/sstp schemes. Other schemes pass through unchanged.
func Resolve(raw string) (string, error) {
	raw = normalizeBridgeURI(strings.TrimSpace(raw))
	if raw == "" {
		return "", nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", &bridgeError{msg: fmt.Sprintf("代理地址无效：%s", err)}
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5":
		return raw, nil
	case "socks5h":
		u.Scheme = "socks5"
		return u.String(), nil
	case "turn", "turns", "sstp":
		return defaultManager.GetLocalSocks5(raw)
	}
	return raw, nil
}

// GetLocalSocks5 maps a bridge URI to its local SOCKS5 endpoint, launching
// the subprocess on first use. Crashed instances keep their map entry so the
// original port can be reused (stable client-pool signature); a listen_failed
// retry switches to a fresh port once.
func (m *Manager) GetLocalSocks5(uri string) (string, error) {
	if _, err := parseAndValidateBridgeURI(uri); err != nil {
		return "", err
	}
	if cached, err := m.CachedLocalSocks5(uri); err != nil {
		return "", err
	} else if cached != "" {
		return cached, nil
	}
	unlock := m.lockURI(uri, true)
	defer unlock()
	if cached, err := m.CachedLocalSocks5(uri); err != nil {
		return "", err
	} else if cached != "" {
		return cached, nil
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return "", &bridgeError{msg: "服务正在退出，TURN/SSTP 转换器已停。"}
	}
	if m.closeCh == nil {
		m.closeCh = make(chan struct{})
	}
	stopCh := m.closeCh
	stalePort := 0
	if inst, ok := m.instances[uri]; ok {
		stalePort = inst.port
	}
	m.launchWG.Add(1)
	m.mu.Unlock()
	defer m.launchWG.Done()

	port := stalePort
	if port == 0 {
		p, err := freePort()
		if err != nil {
			return "", &bridgeError{msg: fmt.Sprintf("无法分配 TURN/SSTP 本地监听端口：%v", err)}
		}
		port = p
	}
	inst, err := m.launch(uri, port, stopCh)
	var berr *bridgeError
	if err != nil {
		if errors.As(err, &berr) && berr.retryNewPort {
			// Port may have been taken by another process (either a stale port
			// or a race after freePort): retry once on a fresh ephemeral port.
			if p, perr := freePort(); perr == nil {
				inst, err = m.launch(uri, p, stopCh)
			}
		}
		if err != nil {
			m.mu.Lock()
			delete(m.instances, uri)
			m.mu.Unlock()
			return "", err
		}
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		terminate(inst)
		removeInstanceFiles(inst)
		return "", &bridgeError{msg: "服务正在退出，TURN/SSTP 转换器已停。"}
	}
	m.instances[uri] = inst
	if m.stopReaper == nil {
		reaperStop := make(chan struct{})
		m.stopReaper = reaperStop
		m.startReaper(reaperStop)
	}
	m.mu.Unlock()
	return inst.socks, nil
}

// CachedLocalSocks5 returns the endpoint of a running URI without side
// effects, or "" when not launched yet.
func (m *Manager) CachedLocalSocks5(uri string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return "", &bridgeError{msg: "服务正在退出，TURN/SSTP 转换器已停。"}
	}
	if inst, ok := m.instances[uri]; ok && inst.alive() {
		inst.lastUse = time.Now()
		return inst.socks, nil
	}
	return "", nil
}

// launch starts one bridge subprocess and waits for readiness; failures
// follow the controlled error-code contract with Chinese guidance.
func (m *Manager) launch(uri string, port int, stopCh <-chan struct{}) (*instance, error) {
	trimmed := strings.TrimSpace(uri)
	u, err := parseAndValidateBridgeURI(trimmed)
	if err != nil {
		return nil, err
	}
	scheme := strings.ToLower(u.Scheme)
	uri = normalizeBridgeURI(trimmed)
	bin := findBinary()
	if bin == "" {
		return nil, &bridgeError{msg: "未找到 TURN/SSTP 转换器 aistudio-proxy-bridge。解决方法任选其一：" +
			"① 使用包含该组件的新版本 Docker 镜像；" +
			"② 在 proxybridge/ 目录执行 bash build.sh（需要 Go >= 1.27）；" +
			"③ 通过环境变量 AISTUDIO_PROXY_BRIDGE_BIN 指定可执行文件。" +
			"在装好之前，turn/turns/sstp 协议的代理无法使用（为防真实 IP 泄露，不会自动降级直连）。"}
	}
	digest := sha256.Sum256([]byte(uri))
	prefix := fmt.Sprintf("bridge-%d-%s-", os.Getpid(), hex.EncodeToString(digest[:])[:16])
	dir := DataDir()
	configPath := filepath.Join(dir, prefix+strconv.Itoa(port)+".json")
	logPath := filepath.Join(dir, prefix+strconv.Itoa(port)+".log")
	readyPath := filepath.Join(dir, prefix+strconv.Itoa(port)+".ready")
	cfg := bridgeConfig(u, port, readyPath)
	// Credentials never outlive the launch: config and ready markers are
	// removed on every exit path (success included).
	defer os.Remove(configPath)
	defer os.Remove(readyPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, &bridgeError{msg: fmt.Sprintf("无法创建或启动 TURN/SSTP 转换器，请检查状态目录权限与可执行文件：%v", err)}
	}
	_ = os.Chmod(dir, 0o700)
	m.sweepOrphanFiles(dir)
	// Restart leftovers of this exact slot (stale prefix files).
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), prefix) {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
	data, _ := json.Marshal(cfg)
	if err := os.WriteFile(configPath, data, 0o600); err != nil {
		return nil, &bridgeError{msg: fmt.Sprintf("无法创建或启动 TURN/SSTP 转换器，请检查状态目录权限与可执行文件：%v", err)}
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, &bridgeError{msg: fmt.Sprintf("无法创建或启动 TURN/SSTP 转换器，请检查状态目录权限与可执行文件：%v", err)}
	}
	cmd := exec.Command(bin, "-config", configPath)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	configureCmdProcAttr(cmd)
	if err := cmd.Start(); err != nil {
		logFile.Close()
		_ = os.Remove(logPath)
		return nil, &bridgeError{msg: fmt.Sprintf("无法创建或启动 TURN/SSTP 转换器，请检查状态目录权限与可执行文件：%v", err)}
	}
	// The child holds its own dup of the fd; drop the parent copy so the
	// kernel reference count reflects only the writer.
	logFile.Close()
	inst := &instance{
		uri: uri, port: port,
		socks:     fmt.Sprintf("socks5://127.0.0.1:%d", port),
		cmd:       cmd,
		done:      make(chan struct{}),
		logPath:   logPath,
		startedAt: time.Now(),
		lastUse:   time.Now(),
	}
	go func() { _ = cmd.Wait(); close(inst.done) }()
	// SSTP handshake budget is 30s plus margin; TURN probe/allocation ~10s.
	timeout := 10 * time.Second
	if scheme == "sstp" {
		timeout = 35 * time.Second
	}
	if !waitBridgeReady(inst, readyPath, timeout, stopCh) || !inst.alive() {
		terminate(inst)
		code := lastStartupCode(logPath)
		detail, ok := startupErrorHints[code]
		if !ok {
			detail = "启动超时或子进程退出"
		}
		// Failed launches are discarded: the controlled code is already in
		// the message and raw child output may echo credentials.
		_ = os.Remove(logPath)
		select {
		case <-stopCh:
			return nil, &bridgeError{msg: "服务正在退出，TURN/SSTP 转换器已停。"}
		default:
		}
		return nil, &bridgeError{
			msg: fmt.Sprintf("%s 转换失败：%s。请检查服务器连通性、账号密码、TLS 证书，以及 TURN RFC6062 / SSTP MS-CHAPv2 支持。",
				strings.ToUpper(scheme), detail),
			retryNewPort: code == "listen_failed",
		}
	}
	logging.Info("proxy", "TURN/SSTP 桥接已启动: %s -> 127.0.0.1:%d", logging.RedactText(uri), port)
	return inst, nil
}

// bridgeConfig builds the child process JSON config for a bridge URI.
func bridgeConfig(u *url.URL, port int, readyFile string) map[string]any {
	scheme := strings.ToLower(u.Scheme)
	host := u.Hostname()
	serverPort := 3478
	switch scheme {
	case "turns":
		serverPort = 5349
	case "sstp":
		serverPort = 443
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.Atoi(p); err == nil {
			serverPort = n
		}
	}
	var username, password string
	if u.User != nil {
		username = u.User.Username()
		password, _ = u.User.Password()
	}
	q := u.Query()
	if username == "" {
		username = q.Get("username")
	}
	if password == "" {
		password = q.Get("password")
	}
	cfg := map[string]any{
		"scheme": scheme, "server": host, "server_port": serverPort,
		"username": username, "password": password,
	}
	if v := strings.ToLower(q.Get("transport")); v != "" {
		cfg["transport"] = v
	}
	if v := q.Get("realm"); v != "" {
		cfg["realm"] = v
	}
	if v := q.Get("sni"); v != "" {
		cfg["tls_server_name"] = v
	}
	if v := q.Get("ca"); v != "" {
		cfg["ca_file"] = v
	}
	if v := strings.ToLower(q.Get("insecure")); v == "true" || v == "1" {
		cfg["insecure"] = true
	}
	if v := q.Get("mtu"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg["mtu"] = n
		}
	}
	cfg["listen_port"] = port
	if readyFile != "" {
		cfg["ready_file"] = readyFile
	}
	return cfg
}

// waitBridgeReady requires the child's own bind confirmation (ready file,
// exact "ready\n" content) before the SOCKS5 handshake check: a foreign
// process may squat the freed dynamic port during the long SSTP window.
func waitBridgeReady(inst *instance, readyFile string, timeout time.Duration, stopCh <-chan struct{}) bool {
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for inst.alive() && time.Now().Before(deadline) {
		if b, err := os.ReadFile(readyFile); err == nil && string(b) == "ready\n" {
			remaining := time.Until(deadline)
			if remaining < 100*time.Millisecond {
				remaining = 100 * time.Millisecond
			}
			return socksHandshake(inst.port, remaining) && inst.alive()
		}
		select {
		case <-stopCh:
			return false
		case <-inst.done:
			return false
		case <-ticker.C:
		}
	}
	return false
}

// lastStartupCode extracts the last controlled error code from the tail of
// the child log (bounded to 400 chars, mirroring the Python log_tail).
func lastStartupCode(logPath string) string {
	f, err := os.Open(logPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	const window = 1600
	buf := make([]byte, window)
	size, _ := f.Seek(0, 2)
	if size > window {
		_, _ = f.Seek(size-window, 0)
	} else {
		_, _ = f.Seek(0, 0)
	}
	n, _ := f.Read(buf)
	tail := string(buf[:n])
	if len(tail) > 400 {
		tail = tail[len(tail)-400:]
	}
	lines := strings.Split(tail, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		code := strings.TrimSpace(lines[i])
		if code == "" {
			continue
		}
		if _, ok := startupErrorHints[code]; ok {
			return code
		}
	}
	return ""
}

// idleMinutes returns the idle reap threshold; invalid or unset defaults to
// 30, 0 disables reaping.
func idleMinutes() float64 {
	raw := strings.TrimSpace(os.Getenv("AISTUDIO_PROXY_BRIDGE_IDLE_MINUTES"))
	if raw == "" {
		return 30
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 30
	}
	return v
}

// ReapIdle removes idle instances (crashed entries are always cleaned
// regardless of the threshold) and deletes their log files.
func (m *Manager) ReapIdle() int {
	idle := time.Duration(idleMinutes() * float64(time.Minute))
	now := time.Now()
	m.mu.Lock()
	keys := make([]string, 0, len(m.instances))
	for k := range m.instances {
		keys = append(keys, k)
	}
	m.mu.Unlock()
	removed := 0
	for _, uri := range keys {
		unlock := m.lockURI(uri, false)
		if unlock == nil {
			continue // concurrent relaunch holds this URI: leave its port alone
		}
		m.mu.Lock()
		inst, ok := m.instances[uri]
		if !ok {
			m.mu.Unlock()
			unlock()
			continue
		}
		if inst.alive() && (idle <= 0 || now.Sub(inst.lastUse) <= idle) {
			m.mu.Unlock()
			unlock()
			continue
		}
		delete(m.instances, uri)
		m.mu.Unlock()
		terminate(inst)
		removeInstanceFiles(inst)
		removed++
		unlock()
	}
	m.sweepOrphanFiles(DataDir())
	return removed
}

// Stats returns the diagnostics overview (URIs redacted).
func (m *Manager) Stats() map[string]any {
	m.mu.Lock()
	items := make([]*instance, 0, len(m.instances))
	for _, inst := range m.instances {
		items = append(items, inst)
	}
	m.mu.Unlock()
	bin := findBinary()
	instances := make([]map[string]any, 0, len(items))
	for _, inst := range items {
		instances = append(instances, map[string]any{
			"port":       inst.port,
			"uri":        logging.RedactText(inst.uri),
			"alive":      inst.alive(),
			"started_at": int(inst.startedAt.Unix()),
		})
	}
	return map[string]any{
		"available":    bin != "",
		"binary":       bin,
		"idle_minutes": idleMinutes(),
		"instances":    instances,
	}
}

// ShutdownAll terminates every bridge subprocess, cancels any in-flight
// launches, and removes state files.
func (m *Manager) ShutdownAll() {
	m.mu.Lock()
	alreadyClosed := m.closed
	m.closed = true
	closeCh := m.closeCh
	stopCh := m.stopReaper
	m.stopReaper = nil
	instances := make([]*instance, 0, len(m.instances))
	for _, inst := range m.instances {
		instances = append(instances, inst)
	}
	m.instances = map[string]*instance{}
	m.mu.Unlock()
	if !alreadyClosed && closeCh != nil {
		close(closeCh)
	}
	if stopCh != nil {
		close(stopCh)
	}
	// Wait for any in-flight launches to observe closeCh and terminate their children.
	m.launchWG.Wait()
	for _, inst := range instances {
		terminate(inst) // outside the lock: terminate+kill can take seconds
		removeInstanceFiles(inst)
	}
}

// Reopen re-enables the manager after shutdown (test isolation).
func (m *Manager) Reopen() {
	m.mu.Lock()
	m.closed = false
	m.closeCh = make(chan struct{})
	m.mu.Unlock()
}

// startReaper sweeps idle instances every 5 minutes until stopCh is closed.
func (m *Manager) startReaper(stopCh <-chan struct{}) {
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				if removed := m.ReapIdle(); removed > 0 {
					logging.Info("proxy", "已回收 %d 个空闲/已退出的 TURN/SSTP 桥接实例。", removed)
				}
			}
		}
	}()
}

// removeInstanceFiles deletes the instance log (config/ready were already
// removed at the end of launch).
func removeInstanceFiles(inst *instance) {
	if inst.logPath != "" {
		_ = os.Remove(inst.logPath)
	}
}

// terminate stops a subprocess: SIGTERM, 3s grace, then SIGKILL.
func terminate(inst *instance) {
	if !inst.alive() {
		return
	}
	_ = signalTerminate(inst.cmd.Process)
	select {
	case <-inst.done:
	case <-time.After(3 * time.Second):
		_ = forceKill(inst.cmd.Process)
		select {
		case <-inst.done:
		case <-time.After(500 * time.Millisecond):
		}
	}
}

var bridgeFileRe = regexp.MustCompile(`^bridge-(\d+)-`)

// sweepOrphanFiles removes bridge state files whose owning process is gone
// (SIGKILL / OOM leftovers). Files embed the pid; dead pids get a 1-hour
// grace period. Pid reuse only ever under-deletes (safe direction). Runs at
// most once per 15 minutes so dead-PID leftovers are eventually cleaned up.
func (m *Manager) sweepOrphanFiles(dir string) {
	now := time.Now()
	m.mu.Lock()
	if !m.lastSweep.IsZero() && now.Sub(m.lastSweep) < 15*time.Minute {
		m.mu.Unlock()
		return
	}
	m.lastSweep = now
	m.mu.Unlock()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		match := bridgeFileRe.FindStringSubmatch(entry.Name())
		if match == nil {
			continue
		}
		pid, err := strconv.Atoi(match[1])
		if err != nil || pid == os.Getpid() {
			continue
		}
		if processAlive(pid) {
			continue // owner still alive (zombie / undecidable): keep
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if now.Sub(info.ModTime()) > time.Hour {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
}

func socksHandshake(port int, timeout time.Duration) bool {
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 500*time.Millisecond)
	if err != nil {
		return false
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))
	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		return false
	}
	buf := make([]byte, 2)
	if _, err := io.ReadFull(conn, buf); err != nil {
		return false
	}
	return buf[0] == 0x05 && buf[1] == 0x00
}

func freePort() (int, error) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

func findBinary() string {
	if v := strings.TrimSpace(os.Getenv("AISTUDIO_PROXY_BRIDGE_BIN")); v != "" {
		if isExecutableFile(v) {
			return v
		}
	}
	binName := "aistudio-proxy-bridge"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	var candidates []string
	if exe, err := os.Executable(); err == nil && exe != "" {
		exeDir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(exeDir, "proxybridge", "bin", binName),
			filepath.Join(exeDir, "bin", binName),
			filepath.Join(exeDir, binName),
		)
	}
	candidates = append(candidates,
		filepath.Join("bin", binName),
		filepath.Join("proxybridge", "bin", binName),
	)
	if runtime.GOOS != "windows" {
		candidates = append(candidates,
			filepath.Join("/app/proxybridge/bin", binName),
			filepath.Join("/usr/local/bin", binName),
		)
	}
	for _, c := range candidates {
		if isExecutableFile(c) {
			abs, err := filepath.Abs(c)
			if err == nil {
				return abs
			}
			return c
		}
	}
	if p, err := exec.LookPath(binName); err == nil && isExecutableFile(p) {
		return p
	}
	return ""
}

// ShutdownAll terminates all bridge subprocesses of the default manager.
func ShutdownAll() { defaultManager.ShutdownAll() }

// Stats exposes the default manager diagnostics for the panel.
func Stats() map[string]any { return defaultManager.Stats() }
