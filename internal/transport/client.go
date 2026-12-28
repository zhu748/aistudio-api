package transport

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"aistudioapi/internal/requestmemory"

	"golang.org/x/net/http2"
)

const (
	generateContentURL = "https://alkalimakersuite-pa.clients6.google.com/$rpc/google.internal.alkali.applications.makersuite.v1.MakerSuiteService/GenerateContent"
	countTokensURL     = "https://alkalimakersuite-pa.clients6.google.com/$rpc/google.internal.alkali.applications.makersuite.v1.MakerSuiteService/CountTokens"
	listModelsURL      = "https://alkalimakersuite-pa.clients6.google.com/$rpc/google.internal.alkali.applications.makersuite.v1.MakerSuiteService/ListModels"
	listQuotaModelsURL = "https://alkalimakersuite-pa.clients6.google.com/$rpc/google.internal.alkali.applications.makersuite.v1.MakerSuiteService/ListQuotaModels"
	benefitTierURL     = "https://alkalimakersuite-pa.clients6.google.com/$rpc/google.internal.alkali.applications.makersuite.v1.MakerSuiteService/GetAiStudioBenefitTier"

	maxNonstreamBodyBytes = 64 << 20
	maxErrorBodyBytes     = 65536
)

// URLs are the upstream RPC endpoints.
var (
	GenerateContentURL = generateContentURL
	CountTokensURL     = countTokensURL
	ListModelsURL      = listModelsURL
	ListQuotaModelsURL = listQuotaModelsURL
	BenefitTierURL     = benefitTierURL
)

const maxPooledClients = 32

// Manager owns the HTTP client pool keyed by proxy URL.
type Manager struct {
	mu          sync.Mutex
	clients     map[string]*http.Client
	clientOrder []string
}

// NewManager creates a transport manager.
func NewManager() *Manager {
	return &Manager{clients: map[string]*http.Client{}}
}

// H2PingIntervalSeconds is the HTTP/2 keepalive PING read-idle interval
// (AISTUDIO_UPSTREAM_H2_PING_INTERVAL_SECONDS or fallback
// AISTUDIO_H2_PING_INTERVAL, clamped to 5..600, default 50s). Keeping the
// default at 50s stays below typical 60s-120s proxy/NAT idle timeouts while
// emitting only ~11 pings over 10 minutes instead of ~23 at 25s, avoiding
// Google GFE ENHANCE_YOUR_CALM / too_many_pings disconnects on long thinking.
func H2PingIntervalSeconds() float64 {
	raw := strings.TrimSpace(os.Getenv("AISTUDIO_UPSTREAM_H2_PING_INTERVAL_SECONDS"))
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv("AISTUDIO_H2_PING_INTERVAL"))
	}
	if raw != "" {
		if v, err := strconv.ParseFloat(raw, 64); err == nil && v >= 5 && v <= 600 {
			return v
		}
	}
	return 50
}

func (m *Manager) touchClientLocked(key string) {
	for i, k := range m.clientOrder {
		if k == key {
			if i == len(m.clientOrder)-1 {
				return
			}
			m.clientOrder = append(m.clientOrder[:i], m.clientOrder[i+1:]...)
			m.clientOrder = append(m.clientOrder, key)
			return
		}
	}
	m.clientOrder = append(m.clientOrder, key)
}

func (m *Manager) clientFor(proxy string) (*http.Client, error) {
	proxy = strings.TrimSpace(proxy)
	m.mu.Lock()
	defer m.mu.Unlock()
	if c, ok := m.clients[proxy]; ok {
		m.touchClientLocked(proxy)
		return c, nil
	}
	base := &http.Transport{
		ForceAttemptHTTP2:   true,
		MaxIdleConns:        6,
		MaxIdleConnsPerHost: 6,
		MaxConnsPerHost:     32,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 15 * time.Second,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
		DialContext:         keepAliveDialer().DialContext,
	}
	if proxy != "" {
		u, err := url.Parse(proxy)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return nil, fmt.Errorf("invalid proxy URL")
		}
		scheme := strings.ToLower(u.Scheme)
		if scheme == "socks5h" {
			u.Scheme = "socks5"
			scheme = "socks5"
		}
		if scheme != "http" && scheme != "https" && scheme != "socks5" {
			return nil, fmt.Errorf("unsupported proxy scheme %q", u.Scheme)
		}
		base.Proxy = http.ProxyURL(u)
	}
	// Configure HTTP/2 PING keepalive on BOTH direct and proxied transports so
	// idle long-thinking streams stay alive through NATs and proxies while still
	// negotiating HTTP/1.1 cleanly when a server does not advertise ALPN h2.
	if h2t, err := http2.ConfigureTransports(base); err == nil {
		h2t.ReadIdleTimeout = time.Duration(H2PingIntervalSeconds() * float64(time.Second))
		h2t.PingTimeout = 15 * time.Second
		h2t.CountError = recordH2Error
	}
	var rt http.RoundTripper = base
	if len(m.clients) >= maxPooledClients && len(m.clientOrder) > 0 {
		evictIdx := 0
		for i, k := range m.clientOrder {
			if k != "" {
				evictIdx = i
				break
			}
		}
		evictKey := m.clientOrder[evictIdx]
		m.clientOrder = append(m.clientOrder[:evictIdx], m.clientOrder[evictIdx+1:]...)
		if old, ok := m.clients[evictKey]; ok {
			if closer, ok := old.Transport.(interface{ CloseIdleConnections() }); ok {
				closer.CloseIdleConnections()
			}
			delete(m.clients, evictKey)
		}
	}
	client := &http.Client{
		Transport: rt,
		// An upstream RPC is sent to its configured endpoint only.
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}
	m.clients[proxy] = client
	m.clientOrder = append(m.clientOrder, proxy)
	return client, nil
}

// Client returns (or creates) a client for the proxy. For malformed proxies it
// returns a client whose transport fails closed rather than leaking direct IP.
func (m *Manager) Client(proxy string) *http.Client {
	c, err := m.clientFor(proxy)
	if err != nil {
		return &http.Client{Transport: errRoundTripper{err: err}}
	}
	return c
}

type errRoundTripper struct{ err error }

func (e errRoundTripper) RoundTrip(*http.Request) (*http.Response, error) { return nil, e.err }

var (
	h2PingFailures    atomic.Int64
	h2TransportErrors atomic.Int64
	h2LastErrorMu     sync.RWMutex
	h2LastError       string
)

func recordH2Error(errType string) {
	if errType == "" {
		return
	}
	h2TransportErrors.Add(1)
	if strings.Contains(errType, "ping") {
		h2PingFailures.Add(1)
	}
	h2LastErrorMu.Lock()
	h2LastError = errType
	h2LastErrorMu.Unlock()
}

// H2PingStatus reports the upstream keepalive configuration and observed HTTP/2 error telemetry.
func H2PingStatus() map[string]any {
	h2LastErrorMu.RLock()
	lastErr := h2LastError
	h2LastErrorMu.RUnlock()
	var lastErrVal any
	if lastErr != "" {
		lastErrVal = lastErr
	}
	return map[string]any{
		"enabled":              true,
		"installed":            true,
		"interval_seconds":     H2PingIntervalSeconds(),
		"ping_timeout_seconds": 15.0,
		"pings_sent":           0,
		"acks_received":        0,
		"ping_failures":        h2PingFailures.Load(),
		"transport_errors":     h2TransportErrors.Load(),
		"last_error":           lastErrVal,
	}
}

func keepAliveDialer() *net.Dialer {
	return &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
}

// CloseIdleConnections closes idle connections in all pooled clients.
func (m *Manager) CloseIdleConnections() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.clients {
		if closer, ok := c.Transport.(interface{ CloseIdleConnections() }); ok {
			closer.CloseIdleConnections()
		}
	}
}

// Response is an upstream response with a bounded buffered body.
type Response struct {
	Status       int
	Header       http.Header
	Body         []byte
	BodyComplete bool
	Trailer      http.Header
	SentHeaders  [][2]string
	HTTPVersion  string
}

// RequestOptions describes an upstream call.
type RequestOptions struct {
	URL      string
	Body     []byte
	Headers  map[string]string
	Cookies  map[string]string
	AuthUser string
	Tier     string
	Proxy    string
	MaxBytes int64
	Timeout  time.Duration
	// OnResponseStatus observes buffered response headers before reading the body.
	OnResponseStatus func(int)
}

// Do performs a buffered upstream request.
func (m *Manager) Do(ctx context.Context, opts RequestOptions) (*Response, error) {
	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}
	client, err := m.clientFor(opts.Proxy)
	if err != nil {
		return nil, err
	}
	req, err := m.buildRequest(ctx, client, opts)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("HTTP request failed: %w", err)
	}
	defer resp.Body.Close()
	if opts.OnResponseStatus != nil {
		opts.OnResponseStatus(resp.StatusCode)
	}
	limit := opts.MaxBytes
	if limit <= 0 {
		limit = maxNonstreamBodyBytes
	}
	sampleOnly := resp.StatusCode >= 300
	if sampleOnly {
		limit = min(limit, maxErrorBodyBytes)
	} else if resp.ContentLength > limit {
		return nil, ErrResponseTooLarge
	}
	mem := requestmemory.FromContext(ctx)
	var size int
	if mem != nil && !sampleOnly && resp.ContentLength > 0 {
		if bounded := min(resp.ContentLength, limit); bounded <= math.MaxInt {
			size = int(bounded)
		}
	}
	body, complete, err := readAllLimit(resp.Body, limit, size, mem.ReserveResponse)
	if err != nil && (!sampleOnly || ctx.Err() != nil || errors.Is(err, requestmemory.ErrLimitExceeded)) {
		return nil, err
	}
	if !complete && !sampleOnly {
		return nil, ErrResponseTooLarge
	}
	// An interrupted diagnostic body does not replace an already received HTTP status.
	return &Response{Status: resp.StatusCode, Header: resp.Header, Body: body, BodyComplete: complete,
		SentHeaders: sentHeaders(req), HTTPVersion: resp.Proto}, nil
}

// sentHeaders snapshots the final wire headers in send order.
func sentHeaders(req *http.Request) [][2]string {
	out := make([][2]string, 0, len(req.Header))
	keys := make([]string, 0, len(req.Header))
	for k := range req.Header {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		for _, v := range req.Header[k] {
			out = append(out, [2]string{k, v})
		}
	}
	return out
}

// DoStream performs a streaming upstream request and returns the raw response.
func (m *Manager) DoStream(ctx context.Context, opts RequestOptions) (*http.Response, error) {
	client, err := m.clientFor(opts.Proxy)
	if err != nil {
		return nil, err
	}
	req, err := m.buildRequest(ctx, client, opts)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("HTTP request failed: %w", err)
	}
	return resp, nil
}

func (m *Manager) buildRequest(ctx context.Context, client *http.Client, opts RequestOptions) (*http.Request, error) {
	if opts.URL == "" {
		return nil, fmt.Errorf("upstream URL is required")
	}
	headers := make(map[string]string, 20)
	for k, v := range DefaultHeaders(opts.AuthUser, opts.Tier) {
		headers[http.CanonicalHeaderKey(k)] = v
	}
	for k, v := range opts.Headers {
		if strings.TrimSpace(v) == "" {
			continue
		}
		headers[http.CanonicalHeaderKey(k)] = v
	}
	if len(opts.Cookies) > 0 {
		filtered := FilterMinimalCookies(opts.Cookies, false)
		if auth := CalculateSAPISIDHASH(opts.Cookies); auth != "" {
			headers["Authorization"] = auth
		}
		if ck := CookieHeader(filtered); ck != "" {
			headers["Cookie"] = ck
		}
	}
	// The caller may override Content-Type for auxiliary RPCs.
	if _, ok := headers["Content-Type"]; !ok {
		headers["Content-Type"] = "application/json+protobuf"
	}
	if err := m.preflight(ctx, client, opts.URL, opts.Proxy, headers); err != nil {
		// Preflight failures are not fatal; the main request will surface the error.
		_ = err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, opts.URL, bytes.NewReader(opts.Body))
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.ContentLength = int64(len(opts.Body))
	req.Header.Set("Content-Length", strconv.Itoa(len(opts.Body)))
	return req, nil
}

func readAllLimit(r io.Reader, limit int64, size int, reserve func(int) error) ([]byte, bool, error) {
	body, err := requestmemory.ReadAllSized(io.LimitReader(r, limit), size, reserve)
	if err != nil {
		return body, false, fmt.Errorf("HTTP response read failed: %w", err)
	}
	if int64(len(body)) < limit {
		return body, true, nil
	}
	// Distinguish EOF exactly at the limit from truncation, including chunked responses.
	var extra [1]byte
	_, err = io.ReadFull(r, extra[:])
	if err == io.EOF {
		return body, true, nil
	}
	if err != nil {
		return body, false, fmt.Errorf("HTTP response read failed: %w", err)
	}
	return body, false, nil
}

// ErrResponseTooLarge indicates the upstream body exceeded the configured cap.
var ErrResponseTooLarge = fmt.Errorf("upstream response exceeds the configured size limit")

var browserManagedHeaders = map[string]bool{
	"user-agent": true, "accept": true, "accept-language": true, "accept-encoding": true,
	"referer": true, "origin": true, "cookie": true, "content-length": true, "host": true,
	"upgrade-insecure-requests": true, "priority": true, "te": true,
	"sec-fetch-site": true, "sec-fetch-mode": true, "sec-fetch-dest": true,
}

type preflightCacheEntry struct {
	expires time.Time
}

const maxPreflightCacheEntries = 256

var (
	preflightMu      sync.Mutex
	preflightCache   = map[string]preflightCacheEntry{}
	preflightPending = map[string]chan struct{}{}
)

func (m *Manager) preflight(ctx context.Context, client *http.Client, targetURL, proxy string, headers map[string]string) error {
	parsed, err := url.Parse(targetURL)
	if err != nil || !strings.HasSuffix(strings.ToLower(parsed.Hostname()), ".clients6.google.com") {
		return nil
	}
	origin := headers["Origin"]
	if origin == "" {
		origin = "https://aistudio.google.com"
	}
	names := make([]string, 0, len(headers))
	for k := range headers {
		lk := strings.ToLower(k)
		if browserManagedHeaders[lk] {
			continue
		}
		names = append(names, lk)
	}
	sort.Strings(names)
	acr := strings.Join(names, ",")
	key := strings.TrimSpace(proxy) + "\x00" + targetURL + "\x00" + origin + "\x00" + acr
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		preflightMu.Lock()
		if entry, ok := preflightCache[key]; ok && time.Now().Before(entry.expires) {
			preflightMu.Unlock()
			return nil
		}
		if pending := preflightPending[key]; pending != nil {
			preflightMu.Unlock()
			select {
			case <-pending:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		preflightPending[key] = make(chan struct{})
		preflightMu.Unlock()
		break
	}
	defer func() {
		preflightMu.Lock()
		close(preflightPending[key])
		delete(preflightPending, key)
		preflightMu.Unlock()
	}()

	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(pctx, http.MethodOptions, targetURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", headers["User-Agent"])
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Language", headers["Accept-Language"])
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Access-Control-Request-Headers", acr)
	req.Header.Set("Referer", headers["Referer"])
	req.Header.Set("Origin", origin)
	req.Header.Set("Sec-Fetch-Dest", "empty")
	req.Header.Set("Sec-Fetch-Mode", "cors")
	req.Header.Set("Sec-Fetch-Site", "same-site")
	req.Header.Set("Priority", "u=4")
	req.Header.Set("Te", "trailers")
	resp, err := client.Do(req)
	ttl := 5 * time.Second
	if err == nil {
		if resp.StatusCode/100 == 2 {
			if maxAge, err := time.ParseDuration(resp.Header.Get("Access-Control-Max-Age") + "s"); err == nil {
				ttl = max(0, min(maxAge, 24*time.Hour))
			}
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if ttl == 0 {
		return nil
	}
	now := time.Now()
	preflightMu.Lock()
	if len(preflightCache) >= maxPreflightCacheEntries {
		for k, v := range preflightCache {
			if !now.Before(v.expires) {
				delete(preflightCache, k)
			}
		}
		for len(preflightCache) >= maxPreflightCacheEntries {
			var oldestKey string
			var oldestExp time.Time
			for k, v := range preflightCache {
				if oldestKey == "" || v.expires.Before(oldestExp) {
					oldestKey = k
					oldestExp = v.expires
				}
			}
			if oldestKey == "" {
				break
			}
			delete(preflightCache, oldestKey)
		}
	}
	preflightCache[key] = preflightCacheEntry{expires: now.Add(ttl)}
	preflightMu.Unlock()
	return nil
}

// IsModelRPC reports whether the URL is a generation RPC.
func IsModelRPC(u string) bool {
	return strings.Contains(u, "GenerateContent") || strings.Contains(u, "StreamGenerateContent")
}

// DecodeJSON is a helper using json.Number preservation.
func DecodeJSON(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	return dec.Decode(v)
}
