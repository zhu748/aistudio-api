package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

const (
	defaultModel       = "gemini-3.7-flash"
	generateContentURL = "https://alkalimakersuite-pa.clients6.google.com/$rpc/google.internal.alkali.applications.makersuite.v1.MakerSuiteService/GenerateContent"
	engineName         = "spidermonkey-159"
)

type MintRequest struct {
	Cookies      string          `json:"cookies"`
	AuthUser     any             `json:"authUser"`
	G1Tier       string          `json:"g1Tier"`
	Model        string          `json:"model"`
	Prompt       string          `json:"prompt"`
	PagePrompt   string          `json:"pagePrompt"`
	Digest       string          `json:"digest"`
	WireContents json.RawMessage `json:"wireContents"`
	Proxy        string          `json:"proxy"`
}

type MintResponse struct {
	OK        bool              `json:"ok"`
	Proof     string            `json:"proof,omitempty"`
	Digest    string            `json:"digest,omitempty"`
	PoolState string            `json:"poolState,omitempty"`
	AcquireMs int64             `json:"acquireMs,omitempty"`
	MintMs    int64             `json:"mintMs,omitempty"`
	Recreated bool              `json:"recreated,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
	Error     string            `json:"error,omitempty"`
}

type SendRPCRequest struct {
	Cookies    string            `json:"cookies"`
	AuthUser   any               `json:"authUser"`
	G1Tier     string            `json:"g1Tier"`
	Model      string            `json:"model"`
	URL        string            `json:"url"`
	Headers    map[string]string `json:"headers"`
	Body       string            `json:"body"`
	PagePrompt string            `json:"pagePrompt"`
	Proxy      string            `json:"proxy"`
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func normalizeProxySetting(raw string) string {
	val := strings.TrimSpace(raw)
	switch strings.ToLower(val) {
	case "", "direct", "none", "off", "false", "0":
		return ""
	default:
		return val
	}
}

func redactProxyURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		if strings.Contains(trimmed, "@") {
			return "[redacted-proxy]"
		}
		return trimmed
	}
	return parsed.Redacted()
}

// validateGoogleURL restricts /v1/rpc/send targets to HTTPS Google domains (SSRF guard).
func validateGoogleURL(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("目标 URL 无法解析: %w", err)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return fmt.Errorf("仅允许 https 目标，拒绝 %q", u.Scheme)
	}
	if u.User != nil {
		return fmt.Errorf("目标 URL 不允许包含认证信息")
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return fmt.Errorf("目标 URL 缺少主机名")
	}
	allowed := false
	for _, suffix := range []string{".google.com", ".googleapis.com", ".googlegen.ai"} {
		if strings.HasSuffix(host, suffix) || host == strings.TrimPrefix(suffix, ".") {
			allowed = true
			break
		}
	}
	if !allowed {
		return fmt.Errorf("目标域名 %q 不在 Google 域白名单内（仅允许 *.google.com / *.googleapis.com / *.googlegen.ai）", host)
	}
	return nil
}

func envInt(name string, defVal int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return defVal
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return defVal
	}
	return n
}

func probeHTTPConnectProxy(ctx context.Context, proxyAddr, target string) bool {
	dialer := &net.Dialer{Timeout: 150 * time.Millisecond}
	conn, err := dialer.DialContext(ctx, "tcp", proxyAddr)
	if err != nil {
		return false
	}
	defer conn.Close()
	deadline := time.Now().Add(300 * time.Millisecond)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	_ = conn.SetDeadline(deadline)
	req := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Host: target},
		Host:   target,
		Header: make(http.Header),
	}
	if err := req.Write(conn); err != nil {
		return false
	}
	resp, err := http.ReadResponse(bufio.NewReader(io.LimitReader(conn, 4096)), req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func discoverProxy() string {
	if raw, ok := os.LookupEnv("AISTUDIO_PROXY"); ok {
		trimmed := strings.TrimSpace(raw)
		if trimmed != "" {
			return normalizeProxySetting(trimmed)
		}
	}
	for _, envName := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"} {
		if raw := strings.TrimSpace(os.Getenv(envName)); raw != "" {
			if norm := normalizeProxySetting(raw); norm != "" {
				return norm
			}
		}
	}
	probeCtx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	for _, port := range []int{7890, 7897, 10808, 10809, 2080} {
		addr := fmt.Sprintf("127.0.0.1:%d", port)
		if probeHTTPConnectProxy(probeCtx, addr, "aistudio.google.com:443") {
			return "http://" + addr
		}
	}
	return ""
}

func main() {
	aistudio.EnsureFallbackDNS()

	defaultListen := os.Getenv("LISTEN_ADDR")
	if defaultListen == "" {
		if port := os.Getenv("PORT"); port != "" {
			defaultListen = "0.0.0.0:" + port
		} else {
			defaultListen = "127.0.0.1:8081"
		}
	}
	defaultStateDir := os.Getenv("WAA_STATE_DIR")
	if defaultStateDir == "" {
		defaultStateDir = filepath.Join(os.TempDir(), "aistudio_waa_workers")
	}
	defaultLocale := os.Getenv("WAA_LOCALE")
	if defaultLocale == "" {
		defaultLocale = "en-US"
	}
	defaultTZ := os.Getenv("AISTUDIO_TIMEZONE")
	if defaultTZ == "" {
		defaultTZ = "America/Los_Angeles"
	}
	maxWorkers := envInt("WAA_MAX_WORKERS", 32)
	idleTTLMinutes := envInt("WAA_IDLE_TTL_MINUTES", 180)

	checkMode := flag.Bool("check", false, "Verify runtime binary and exit")
	listenAddr := flag.String("listen", defaultListen, "HTTP listen address")
	proxyURL := flag.String("proxy", "", "Upstream HTTP/HTTPS/SOCKS5 proxy URL")
	stateDir := flag.String("state-dir", defaultStateDir, "Directory for worker fingerprints and interpreter cache")
	locale := flag.String("locale", defaultLocale, "Browser profile locale")
	timezone := flag.String("timezone", defaultTZ, "Browser profile IANA timezone")
	sharedSecret := flag.String("shared-secret", os.Getenv("SIGNER_SHARED_SECRET"), "Bearer token required for /v1/* endpoints (empty = auth disabled, loopback-only recommended)")
	flag.Parse()

	if *checkMode {
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{
			"ok":     true,
			"engine": engineName,
			"mode":   "http",
		})
		return
	}

	proxyFlagSet := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "proxy" {
			proxyFlagSet = true
		}
	})
	var effectiveProxy string
	if proxyFlagSet {
		effectiveProxy = normalizeProxySetting(*proxyURL)
	} else {
		effectiveProxy = discoverProxy()
	}

	if err := validateListenAddress(*listenAddr, *sharedSecret); err != nil {
		slog.Error("签名器监听配置无效", "error", err)
		os.Exit(1)
	}

	pool := NewWorkerPool(*stateDir, effectiveProxy, *locale, *timezone, maxWorkers, time.Duration(idleTTLMinutes)*time.Minute)
	defer pool.CloseAll()
	reaperCtx, reaperCancel := context.WithCancel(context.Background())
	defer reaperCancel()
	pool.StartReaper(reaperCtx)

	requireAuth := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			secret := strings.TrimSpace(*sharedSecret)
			if secret == "" {
				next(w, r)
				return
			}
			auth := r.Header.Get("Authorization")
			token, ok := strings.CutPrefix(auth, "Bearer ")
			if !ok || subtle.ConstantTimeCompare([]byte(strings.TrimSpace(token)), []byte(secret)) != 1 {
				writeJSON(w, http.StatusUnauthorized, map[string]any{
					"ok":    false,
					"error": "unauthorized: missing or invalid bearer token",
				})
				return
			}
			next(w, r)
		}
	}
	withBodyLimit := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			r.Body = http.MaxBytesReader(w, r.Body, 32<<20)
			next(w, r)
		}
	}

	mux := http.NewServeMux()

	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"status":  "ok",
			"engine":  engineName,
			"workers": pool.ActiveCount(),
		})
	})

	mux.HandleFunc("POST /v1/proof/mint", withBodyLimit(requireAuth(func(w http.ResponseWriter, r *http.Request) {
		var req MintRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, MintResponse{OK: false, Error: "invalid JSON body: " + err.Error()})
			return
		}
		if strings.TrimSpace(req.Cookies) == "" {
			writeJSON(w, http.StatusBadRequest, MintResponse{OK: false, Error: "cookies are required"})
			return
		}

		authUser := parseAuthUser(req.AuthUser)
		digest := strings.TrimSpace(req.Digest)
		var pageOverride *string
		if req.PagePrompt != "" {
			pageOverride = &req.PagePrompt
		}
		bindingPrompt, pagePrompt := resolveBindingAndPagePrompts(req.WireContents, req.Prompt, pageOverride)
		if digest == "" {
			sum := sha256.Sum256([]byte(bindingPrompt))
			digest = hex.EncodeToString(sum[:])
		}

		ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
		defer cancel()

		acquireStart := time.Now()
		worker, poolState, err := pool.AcquireWorker(ctx, req.Cookies, authUser, req.Model, req.Proxy, false)
		acquireMs := time.Since(acquireStart).Milliseconds()
		if err != nil {
			slog.Warn("获取 WAA Worker 失败", "auth_user", authUser, "acquire_ms", acquireMs, "error", err)
			writeJSON(w, http.StatusBadGateway, MintResponse{OK: false, Error: err.Error()})
			return
		}

		recreated := false
		mintStart := time.Now()
		proof, protoHeaders, err := worker.ProofByDigest(ctx, digest, pagePrompt)
		mintMs := time.Since(mintStart).Milliseconds()
		if err != nil && ctx.Err() == nil && poolState == "hot" {
			slog.Warn("热 Worker 签名失败，正在重建 Worker 重试", "auth_user", authUser, "error", err)
			failedWorker := worker
			recreateStart := time.Now()
			worker, poolState, err = pool.AcquireWorkerReplacing(ctx, req.Cookies, authUser, req.Model, req.Proxy, failedWorker)
			acquireMs += time.Since(recreateStart).Milliseconds()
			recreated = poolState == "cold"
			if err == nil {
				mintStart = time.Now()
				proof, protoHeaders, err = worker.ProofByDigest(ctx, digest, pagePrompt)
				mintMs = time.Since(mintStart).Milliseconds()
			}
		}
		if err != nil {
			slog.Warn("生成 WAA Proof 失败", "auth_user", authUser, "pool_state", poolState, "acquire_ms", acquireMs, "mint_ms", mintMs, "recreated", recreated, "error", err)
			writeJSON(w, http.StatusBadGateway, MintResponse{OK: false, Error: err.Error()})
			return
		}

		headers := buildSessionHeaders(ctx, worker, protoHeaders, req.G1Tier)
		slog.Info(
			"生成 WAA Proof 成功",
			"auth_user", authUser,
			"pool_state", poolState,
			"recreated", recreated,
			"acquire_ms", acquireMs,
			"mint_ms", mintMs,
			"digest", digest[:min(8, len(digest))],
			"page_prompt_len", len(pagePrompt),
			"proof_len", len(proof),
			"elapsed_ms", mintMs,
		)

		writeJSON(w, http.StatusOK, MintResponse{
			OK:        true,
			Proof:     proof,
			Digest:    digest,
			PoolState: poolState,
			AcquireMs: acquireMs,
			MintMs:    mintMs,
			Recreated: recreated,
			Headers:   headers,
		})
	})))

	// POST /v1/rpc/send: forwards protected RPC through the Worker's Firefox 159 uTLS/HTTP2 transport.
	mux.HandleFunc("POST /v1/rpc/send", withBodyLimit(requireAuth(func(w http.ResponseWriter, r *http.Request) {
		var req SendRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid JSON body: " + err.Error()})
			return
		}
		if strings.TrimSpace(req.Cookies) == "" || strings.TrimSpace(req.Body) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "cookies and body are required"})
			return
		}
		targetURL := strings.TrimSpace(req.URL)
		if targetURL == "" {
			targetURL = generateContentURL
		}
		if err := validateGoogleURL(targetURL); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		authUser := parseAuthUser(req.AuthUser)

		worker, _, err := pool.AcquireWorker(r.Context(), req.Cookies, authUser, req.Model, req.Proxy, false)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
			return
		}

		protoHeaders, err := worker.ProtocolHeaders(r.Context(), "")
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		hdrs := mergeSendHeaders(r.Context(), worker, targetURL, protoHeaders, req.Headers, req.G1Tier)
		if hdrs.Get("Content-Type") == "" {
			hdrs.Set("Content-Type", "application/json+protobuf")
		}

		resp, err := worker.SendProtected(r.Context(), aistudio.ProtectedRequest{
			URL:        targetURL,
			Headers:    hdrs,
			Body:       []byte(req.Body),
			Model:      req.Model,
			PagePrompt: req.PagePrompt,
		})
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		defer resp.Body.Close()

		if ct := resp.Header.Get("Content-Type"); ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		w.Header().Set("X-Upstream-Status", strconv.Itoa(resp.StatusCode))
		w.WriteHeader(resp.StatusCode)

		flusher, canFlush := w.(http.Flusher)
		buf := make([]byte, 32*1024)
		for {
			n, readErr := resp.Body.Read(buf)
			if n > 0 {
				if _, writeErr := w.Write(buf[:n]); writeErr != nil {
					break
				}
				if canFlush {
					flusher.Flush()
				}
			}
			if readErr != nil {
				break
			}
		}
	})))

	server := &http.Server{
		Addr:              *listenAddr,
		Handler:           mux,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-stop
		slog.Info("正在关闭 WAA Signer 服务...")
		reaperCancel()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
		pool.CloseAll()
	}()

	slog.Info("WAA Signer 服务已启动 (Mag1cFall/AIStudio2API SpiderMonkey 159 / Firefox 159 内核)", "listen", *listenAddr, "proxy", redactProxyURL(effectiveProxy), "state_dir", *stateDir)
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		slog.Error("服务异常退出", "error", err)
		os.Exit(1)
	}
}
