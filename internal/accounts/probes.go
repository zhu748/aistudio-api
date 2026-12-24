package accounts

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"aistudioapi/internal/logging"
	"aistudioapi/internal/proxybridge"
	"aistudioapi/internal/transport"
)

var (
	emailOPEP     = regexp.MustCompile(`"oPEP7c"\s*:\s*"([^"@]+@[^"]+)"`)
	emailDataAU   = regexp.MustCompile(`data-au\s*=\s*"(\d+)"\s+data-email\s*=\s*"([^"@\s]+@[^"\s]+)"`)
	emailAUData   = regexp.MustCompile(`data-email\s*=\s*"([^"@\s]+@[^"\s]+)"\s+data-au\s*=\s*"(\d+)"`)
	authUserNumRe = regexp.MustCompile(`^\d+$`)
)

// HTTPStatusError records a non-OK HTTP status returned by a probe or rotation RPC.
type HTTPStatusError struct {
	Op     string
	Status int
}

func (e *HTTPStatusError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("%s: HTTP %d", e.Op, e.Status)
}

func sanitizeAuthUser(authUser string) string {
	trimmed := strings.TrimSpace(authUser)
	if trimmed == "" || !authUserNumRe.MatchString(trimmed) {
		return "0"
	}
	return trimmed
}

func probeClient(proxy string, timeout time.Duration, followRedirects bool) (*http.Client, func(), error) {
	normalized := transport.NormalizeProxyURL(strings.TrimSpace(proxy))
	resolved, err := proxybridge.Resolve(normalized)
	if err != nil {
		return nil, nil, err
	}
	tr := &http.Transport{
		ForceAttemptHTTP2:   true,
		MaxIdleConns:        4,
		MaxIdleConnsPerHost: 4,
		TLSHandshakeTimeout: 10 * time.Second,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
	}
	if resolved != "" {
		u, err := url.Parse(resolved)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return nil, nil, fmt.Errorf("invalid proxy URL")
		}
		if strings.EqualFold(u.Scheme, "socks5h") {
			u.Scheme = "socks5"
		}
		tr.Proxy = http.ProxyURL(u)
	}
	client := &http.Client{
		Transport: tr,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if !followRedirects {
				return http.ErrUseLastResponse
			}
			if len(via) >= 5 {
				return fmt.Errorf("stopped after 5 redirects")
			}
			return nil
		},
	}
	return client, tr.CloseIdleConnections, nil
}

func cookieHeaderFromMap(cookies map[string]string) string {
	parts := make([]string, 0, len(cookies))
	for k, v := range cookies {
		if v != "" {
			parts = append(parts, k+"="+v)
		}
	}
	return strings.Join(parts, "; ")
}

// ProbeAccountEmail discovers the account email.
func ProbeAccountEmail(ctx context.Context, cookies map[string]string, authUser, proxy string) (string, error) {
	authUser = sanitizeAuthUser(authUser)
	client, cleanup, err := probeClient(proxy, 8*time.Second, true)
	if err != nil {
		return "", err
	}
	defer cleanup()
	cookieHdr := transport.CookieHeader(transport.FilterMinimalCookies(cookies, false))
	if cookieHdr == "" {
		cookieHdr = cookieHeaderFromMap(cookies)
	}
	urls := []string{
		"https://ogs.google.com/u/" + authUser + "/widget/account",
		"https://aistudio.google.com/u/" + authUser + "/prompts/new_chat",
	}
	var lastErr error
	for _, u := range urls {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			continue
		}
		req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:152.0) Gecko/20100101 Firefox/152.0")
		req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
		req.Header.Set("Cookie", cookieHdr)
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		resp.Body.Close()
		var fallbackEmail string
		for _, m := range emailDataAU.FindAllSubmatch(body, -1) {
			if len(m) > 2 {
				if string(m[1]) == authUser {
					return string(m[2]), nil
				}
				if fallbackEmail == "" {
					fallbackEmail = string(m[2])
				}
			}
		}
		for _, m := range emailAUData.FindAllSubmatch(body, -1) {
			if len(m) > 2 {
				if string(m[2]) == authUser {
					return string(m[1]), nil
				}
				if fallbackEmail == "" {
					fallbackEmail = string(m[1])
				}
			}
		}
		if m := emailOPEP.FindSubmatch(body); len(m) > 1 {
			return string(m[1]), nil
		}
		if fallbackEmail != "" {
			return fallbackEmail, nil
		}
	}
	return "", lastErr
}

// ProbeAccountTier queries the AI Studio benefit tier.
func ProbeAccountTier(ctx context.Context, cookies map[string]string, authUser, proxy string) (string, error) {
	authUser = sanitizeAuthUser(authUser)
	client, cleanup, err := probeClient(proxy, 8*time.Second, false)
	if err != nil {
		return "", err
	}
	defer cleanup()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, transport.BenefitTierURL, strings.NewReader("[]"))
	if err != nil {
		return "", err
	}
	headers := transport.DefaultHeaders(authUser, "")
	if auth := transport.CalculateSAPISIDHASH(cookies); auth != "" {
		headers["Authorization"] = auth
	}
	if ck := transport.CookieHeader(transport.FilterMinimalCookies(cookies, false)); ck != "" {
		headers["Cookie"] = ck
	} else if ck := cookieHeaderFromMap(cookies); ck != "" {
		headers["Cookie"] = ck
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != 200 {
		return "", &HTTPStatusError{Op: "tier probe failed", Status: resp.StatusCode}
	}
	details := transport.ParseBenefitTierDetails(string(body))
	if details.Tier != "" {
		if details.Tier == "Ultra" && details.IsTrial {
			logging.Debug("accounts", "GetAiStudioBenefitTier 检测到 Ultra 试用标记 (slot[2]=%v): raw=%v", details.Flag2, details.Raw)
		}
		return details.Tier, nil
	}
	return "Free", nil
}

// ErrMissingRotationSeed reports that cookies lack any short-lived seed accepted by RotateCookies.
var ErrMissingRotationSeed = errors.New("missing cookie rotation seed")

// RotateCookiesURL and WarmupSessionURL are overridable in tests.
var (
	RotateCookiesURL = "https://accounts.google.com/RotateCookies"
	WarmupSessionURL = "https://aistudio.google.com/"
)

// WarmupResult holds the HTTP outcome and any whitelisted rolling Set-Cookie
// updates returned while visiting AI Studio.
type WarmupResult struct {
	Status  int
	Alive   bool
	Updated map[string]string
}

func hasRotationSeed(cookies map[string]string) bool {
	for _, k := range []string{"LSID", "__Host-1PLSID", "__Host-3PLSID", "__Secure-1PSIDTS", "__Secure-3PSIDTS"} {
		if strings.TrimSpace(cookies[k]) != "" {
			return true
		}
	}
	return false
}

// WarmupSession visits AI Studio without following redirects to capture any
// rolling Set-Cookie updates and verify whether the session is still signed in.
func WarmupSession(ctx context.Context, cookies map[string]string, proxy string) (WarmupResult, error) {
	if len(cookies) == 0 {
		return WarmupResult{Alive: false}, nil
	}
	cookieHdr := transport.CookieHeader(transport.FilterMinimalCookies(cookies, false))
	if cookieHdr == "" {
		cookieHdr = cookieHeaderFromMap(cookies)
	}
	if cookieHdr == "" {
		return WarmupResult{Alive: false}, nil
	}
	client, cleanup, err := probeClient(proxy, 15*time.Second, false)
	if err != nil {
		return WarmupResult{Alive: true}, err
	}
	defer cleanup()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, WarmupSessionURL, nil)
	if err != nil {
		return WarmupResult{Alive: true}, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:152.0) Gecko/20100101 Firefox/152.0")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Cookie", cookieHdr)
	resp, err := client.Do(req)
	if err != nil {
		return WarmupResult{Alive: true}, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	alive := true
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		loc := strings.ToLower(resp.Header.Get("Location"))
		if strings.Contains(loc, "/welcome") || strings.Contains(loc, "servicelogin") || strings.Contains(loc, "accounts.google.com") {
			alive = false
		}
	}
	updated := ExtractSetCookies(resp.Header)
	if updated == nil {
		updated = map[string]string{}
	}
	return WarmupResult{Status: resp.StatusCode, Alive: alive, Updated: updated}, nil
}

// ProbeSession checks whether the session is still signed in.
func ProbeSession(ctx context.Context, cookies map[string]string, proxy string) (bool, error) {
	client, cleanup, err := probeClient(proxy, 10*time.Second, false)
	if err != nil {
		return false, err
	}
	defer cleanup()
	cookieHdr := transport.CookieHeader(transport.FilterMinimalCookies(cookies, false))
	if cookieHdr == "" {
		cookieHdr = cookieHeaderFromMap(cookies)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, WarmupSessionURL, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:152.0) Gecko/20100101 Firefox/152.0")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Cookie", cookieHdr)
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		loc := strings.ToLower(resp.Header.Get("Location"))
		if strings.Contains(loc, "/welcome") || strings.Contains(loc, "servicelogin") || strings.Contains(loc, "accounts.google.com") {
			return false, nil
		}
		return true, nil
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return true, nil
	}
	return false, &HTTPStatusError{Op: "session probe failed", Status: resp.StatusCode}
}

// RotateCookies asks Google to rotate rolling session cookies.
func RotateCookies(ctx context.Context, cookies map[string]string, proxy string) (map[string]string, error) {
	if !hasRotationSeed(cookies) {
		return nil, ErrMissingRotationSeed
	}
	cookieHdr := transport.CookieHeader(transport.FilterMinimalCookies(cookies, true))
	if cookieHdr == "" {
		cookieHdr = cookieHeaderFromMap(cookies)
	}
	if cookieHdr == "" {
		return nil, ErrMissingRotationSeed
	}
	client, cleanup, err := probeClient(proxy, 15*time.Second, false)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	body := `[null,"-1234567890",0]`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, RotateCookiesURL, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://accounts.google.com")
	req.Header.Set("Referer", "https://accounts.google.com/RotateCookiesPage")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:152.0) Gecko/20100101 Firefox/152.0")
	req.Header.Set("Cookie", cookieHdr)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &HTTPStatusError{Op: "rotation rejected", Status: resp.StatusCode}
	}
	updated := ExtractSetCookies(resp.Header)
	if updated == nil {
		updated = map[string]string{}
	}
	return updated, nil
}

// ExtractSetCookies parses Set-Cookie headers into whitelisted, non-expired rotating cookies.
func ExtractSetCookies(headers http.Header) map[string]string {
	if len(headers) == 0 {
		return nil
	}
	resp := http.Response{Header: headers}
	now := time.Now()
	var updated map[string]string
	for _, c := range resp.Cookies() {
		if c.Value == "deleted" || c.Value == "" {
			continue
		}
		if strings.HasSuffix(strings.ToLower(c.Domain), "gstatic.com") {
			continue
		}
		if c.MaxAge < 0 || strings.Contains(strings.ToLower(c.Raw), "max-age=0") {
			continue
		}
		if !c.Expires.IsZero() && c.Expires.Before(now) {
			continue
		}
		if transport.RotateCookieWhitelist[c.Name] {
			if updated == nil {
				updated = map[string]string{}
			}
			updated[c.Name] = c.Value
		}
	}
	return updated
}

// ApplySetCookies merges rotated cookies into the current set.
func ApplySetCookies(current map[string]string, updated map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range current {
		out[k] = v
	}
	for k, v := range updated {
		if transport.RotateCookieWhitelist[k] && v != "" {
			out[k] = v
		}
	}
	return out
}
