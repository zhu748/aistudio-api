// Package waa implements the WAA proof signer client and daemon lifecycle.
package waa

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"aistudioapi/internal/transport"
	"aistudioapi/internal/wire"
)

// ErrEmptyCookies indicates proof minting cannot run without authentication cookies.
var ErrEmptyCookies = errors.New("Cannot mint proof: cookies are empty")

type signerHTTPError struct {
	status int
	msg    string
}

func (e *signerHTTPError) Error() string { return e.msg }

// Signer mints WAA proof tokens.
type Signer struct {
	mu        sync.Mutex
	serverURL string
	secret    string
	client    *http.Client
	cache     map[string]cacheEntry
	cacheTTL  time.Duration
}

type cacheEntry struct {
	proof   string
	headers map[string]string
	expires time.Time
}

// NewSigner creates a signer bound to a server URL.
func NewSigner(serverURL, secret string) *Signer {
	if serverURL == "" {
		serverURL = DefaultServerURL()
	}
	normalized := strings.TrimRight(serverURL, "/")
	ttl := 0 * time.Second
	if v := strings.TrimSpace(os.Getenv("AISTUDIO_WAA_PROOF_CACHE_TTL")); v != "" {
		if d, err := time.ParseDuration(v + "s"); err == nil && d > 0 {
			ttl = d
		}
	}
	return &Signer{
		serverURL: normalized,
		secret:    secret,
		client:    newSignerHTTPClient(normalized, signerTimeout()),
		cache:     map[string]cacheEntry{},
		cacheTTL:  ttl,
	}
}

func newSignerHTTPClient(serverURL string, timeout time.Duration) *http.Client {
	tr := &http.Transport{
		MaxIdleConns:        8,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     90 * time.Second,
	}
	if transport.IsLocalhost(hostOf(serverURL)) {
		// Never let HTTP_PROXY / ALL_PROXY hijack loopback signer calls.
		tr.Proxy = nil
	} else {
		tr.Proxy = http.ProxyFromEnvironment
	}
	return &http.Client{Timeout: timeout, Transport: tr}
}

// Healthy reports whether the configured signer responds 200 to /health.
func (s *Signer) Healthy(ctx context.Context) bool {
	if s == nil || s.serverURL == "" {
		return false
	}
	return HealthCheck(ctx, s.serverURL)
}

// DefaultServerURL returns the default local signer URL.
func DefaultServerURL() string {
	for _, key := range []string{"AISTUDIO_WAA_SERVER", "AISTUDIO_PROOF_SERVER_URL", "AISTUDIO_WAA_URL"} {
		if v := strings.TrimSpace(os.Getenv(key)); strings.HasPrefix(v, "http://") || strings.HasPrefix(v, "https://") {
			return v
		}
	}
	return "http://127.0.0.1:8081"
}

func signerTimeout() time.Duration {
	seconds := 95.0
	if v := strings.TrimSpace(os.Getenv("AISTUDIO_SIGNER_TIMEOUT")); v != "" {
		if n, err := strconv.ParseFloat(v, 64); err == nil && !math.IsNaN(n) && !math.IsInf(n, 0) && n >= 5 && n <= 600 {
			seconds = n
		}
	}
	return time.Duration(seconds * float64(time.Second))
}

// ServerURL returns the signer base URL.
func (s *Signer) ServerURL() string { return s.serverURL }

// IsLocal reports whether the signer is a loopback service.
func (s *Signer) IsLocal() bool {
	return transport.IsLocalhost(hostOf(s.serverURL))
}

func normalizedPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	}
	return ""
}

func (s *Signer) shouldSendSecret() bool {
	if s.secret == "" {
		return false
	}
	if s.IsLocal() {
		return true
	}
	allowed := strings.TrimRight(strings.TrimSpace(os.Getenv("AISTUDIO_SIGNER_SECRET_URL")), "/")
	if allowed == "" {
		return false
	}
	au, err1 := url.Parse(allowed)
	su, err2 := url.Parse(s.serverURL)
	if err1 != nil || err2 != nil {
		return false
	}
	return strings.EqualFold(au.Scheme, su.Scheme) &&
		strings.EqualFold(au.Hostname(), su.Hostname()) &&
		normalizedPort(au) == normalizedPort(su)
}

func hostOf(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Hostname()
	}
	u := strings.TrimPrefix(strings.TrimPrefix(raw, "http://"), "https://")
	if i := strings.Index(u, "/"); i >= 0 {
		u = u[:i]
	}
	if h, _, err := net.SplitHostPort(u); err == nil {
		return h
	}
	return strings.Trim(u, "[]")
}

// MintResult is a minted proof plus the headers to apply upstream.
type MintResult struct {
	Proof     string
	Headers   map[string]string
	PoolState string
	AcquireMs int64
	MintMs    int64
	Recreated bool
}

// MintProof requests a new proof token.
func (s *Signer) MintProof(ctx context.Context, cookies map[string]string, authUser, tier, model, digest string, wireContents []any, proxy string) (*MintResult, error) {
	return s.MintProofWithPrompt(ctx, cookies, authUser, tier, model, digest, "", wireContents, proxy)
}

// MintProofWithPrompt requests a new proof token. When digest is already computed,
// sending prompt avoids marshaling and parsing full wireContents over HTTP.
func (s *Signer) MintProofWithPrompt(ctx context.Context, cookies map[string]string, authUser, tier, model, digest, pagePrompt string, wireContents []any, proxy string) (*MintResult, error) {
	if s == nil {
		return nil, fmt.Errorf("waa signer is nil")
	}
	filtered := transport.FilterMinimalCookies(cookies, false)
	cookieHeader := transport.CookieHeader(filtered)
	if cookieHeader == "" {
		return nil, ErrEmptyCookies
	}
	g1Tier := "TIER0"
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case "pro", "pro_trial", "pro-trial", "protrial", "trial_pro", "trial-pro", "trialpro":
		g1Tier = "TIER1"
	case "ultra", "ultra_20x":
		g1Tier = "TIER2"
	case "plus":
		g1Tier = "TIER0"
	}
	if !strings.HasPrefix(model, "models/") {
		model = "models/" + model
	}
	authUserNum := 0
	if n, ok := transport.ParseInt(authUser); ok {
		authUserNum = n
	}
	payload := map[string]any{
		"cookies":  cookieHeader,
		"authUser": authUserNum,
		"g1Tier":   g1Tier,
		"model":    model,
	}
	if digest != "" {
		payload["digest"] = digest
	}
	if pagePrompt != "" {
		payload["pagePrompt"] = pagePrompt
	}
	if digest == "" && wireContents != nil {
		payload["wireContents"] = wireContents
	}
	if proxy != "" {
		payload["proxy"] = proxy
	} else {
		payload["proxy"] = "direct"
	}
	key := s.cacheKey(digest, authUser, tier, model, cookieHeader, proxy)
	if proof, headers, ok := s.cacheGet(key); ok {
		return &MintResult{Proof: proof, Headers: headers, PoolState: "cache"}, nil
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	var lastErr error
	for attempt := 1; attempt <= 2; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		result, err := s.mintOnce(ctx, body)
		if err == nil {
			s.cacheSet(key, result.Proof, result.Headers)
			return result, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Never retry deterministic 4xx client/auth failures from the signer.
		var httpErr *signerHTTPError
		if errors.As(err, &httpErr) && httpErr.status >= 400 && httpErr.status < 500 {
			return nil, err
		}
		if attempt == 1 {
			if s.IsLocal() && strings.Contains(err.Error(), "proof signer request failed:") {
				// Best-effort respawn of the local signer daemon before retrying.
				_ = EnsureSignerReadyContext(ctx, s.serverURL, proxy)
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(500 * time.Millisecond):
			}
		}
	}
	return nil, lastErr
}

func (s *Signer) mintOnce(ctx context.Context, body []byte) (*MintResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.serverURL+"/v1/proof/mint", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if s.shouldSendSecret() {
		req.Header.Set("Authorization", "Bearer "+s.secret)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("proof signer request failed: %w", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	var out struct {
		OK        bool              `json:"ok"`
		Proof     string            `json:"proof"`
		Error     string            `json:"error"`
		PoolState string            `json:"poolState"`
		AcquireMs int64             `json:"acquireMs"`
		MintMs    int64             `json:"mintMs"`
		Recreated bool              `json:"recreated"`
		Headers   map[string]string `json:"headers"`
	}
	parsed := json.Unmarshal(data, &out) == nil
	if resp.StatusCode >= 400 {
		msg := strings.TrimSpace(out.Error)
		if !parsed || msg == "" {
			if bodySnippet := strings.TrimSpace(truncate(string(data), 300)); bodySnippet != "" {
				msg = bodySnippet
			}
		}
		if msg != "" {
			return nil, &signerHTTPError{status: resp.StatusCode, msg: fmt.Sprintf("Local proof signer returned HTTP %d: %s", resp.StatusCode, msg)}
		}
		return nil, &signerHTTPError{status: resp.StatusCode, msg: fmt.Sprintf("Local proof signer returned HTTP %d", resp.StatusCode)}
	}
	if !parsed {
		return nil, fmt.Errorf("invalid proof signer response")
	}
	if !out.OK || out.Proof == "" {
		return nil, fmt.Errorf("Proof minting failed: %s", out.Error)
	}
	return &MintResult{
		Proof:     out.Proof,
		Headers:   out.Headers,
		PoolState: out.PoolState,
		AcquireMs: out.AcquireMs,
		MintMs:    out.MintMs,
		Recreated: out.Recreated,
	}, nil
}

func (s *Signer) cacheKey(digest, authUser, tier, model, cookieHeader, proxy string) string {
	if s.cacheTTL <= 0 {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{digest, authUser, tier, model, cookieHeader, proxy}, "\x00")))
	return hex.EncodeToString(sum[:])
}

func cloneStringMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func (s *Signer) cacheGet(key string) (string, map[string]string, bool) {
	if key == "" {
		return "", nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.cache[key]
	if !ok || time.Now().After(e.expires) {
		if ok {
			delete(s.cache, key)
		}
		return "", nil, false
	}
	return e.proof, cloneStringMap(e.headers), true
}

const maxProofCacheEntries = 256

func (s *Signer) cacheSet(key, proof string, headers map[string]string) {
	if key == "" {
		return
	}
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.cache) >= maxProofCacheEntries {
		for k, v := range s.cache {
			if now.After(v.expires) {
				delete(s.cache, k)
			}
		}
		for len(s.cache) >= maxProofCacheEntries {
			var oldestKey string
			var oldestExp time.Time
			for k, v := range s.cache {
				if oldestKey == "" || v.expires.Before(oldestExp) {
					oldestKey = k
					oldestExp = v.expires
				}
			}
			if oldestKey == "" {
				break
			}
			delete(s.cache, oldestKey)
		}
	}
	s.cache[key] = cacheEntry{proof: proof, headers: cloneStringMap(headers), expires: now.Add(s.cacheTTL)}
}

// InvalidateProofCache clears cached proofs.
func (s *Signer) InvalidateProofCache() {
	s.mu.Lock()
	s.cache = map[string]cacheEntry{}
	s.mu.Unlock()
}

// ComputeContentDigest computes the prompt digest and character count by
// streaming directly into SHA-256 without allocating a multi-MB joined string.
func ComputeContentDigest(contents []*wire.Content) (int, string) {
	h := sha256.New()
	totalLen := 0
	first := true
	space := []byte{' '}
	writePart := func(s string) {
		if !first {
			_, _ = h.Write(space)
			totalLen++
		}
		first = false
		if s != "" {
			_, _ = io.WriteString(h, s)
			totalLen += len(s)
		}
	}
	for _, c := range contents {
		if c == nil {
			continue
		}
		for _, p := range c.Parts {
			if p == nil {
				continue
			}
			if p.Text != nil {
				writePart(*p.Text)
			} else if p.InlineData != nil {
				writePart(p.InlineData[1])
			} else if p.FileID != nil {
				writePart(*p.FileID)
			} else {
				writePart("")
			}
		}
	}
	return totalLen, hex.EncodeToString(h.Sum(nil))
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
