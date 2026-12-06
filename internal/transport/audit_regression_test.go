package transport

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestFilterMinimalCookiesDeterministicOrder(t *testing.T) {
	cookies := map[string]string{
		"SID":            "sid-val",
		"HSID":           "hsid-val",
		"z_extra":        "z",
		"a_extra":        "a",
		"m_extra":        "m",
		"__Secure-3PSID": "3psid",
		"empty":          "",
	}
	first := CookieHeader(FilterMinimalCookies(cookies, false))
	for i := 0; i < 32; i++ {
		got := CookieHeader(FilterMinimalCookies(cookies, false))
		if got != first {
			t.Fatalf("non-deterministic CookieHeader: run %d got %q, want %q", i, got, first)
		}
	}
}

func TestNormalizeProxyURLPreservesSocks5h(t *testing.T) {
	in := "socks5h://user:pass@127.0.0.1:1080"
	if got := NormalizeProxyURL(in); got != in {
		t.Fatalf("NormalizeProxyURL(%q) = %q, want unchanged", in, got)
	}
}

func TestPreflightCacheEvictsOldestAtCapacity(t *testing.T) {
	preflightMu.Lock()
	orig := preflightCache
	preflightCache = map[string]preflightCacheEntry{}
	preflightMu.Unlock()
	t.Cleanup(func() {
		preflightMu.Lock()
		preflightCache = orig
		preflightMu.Unlock()
	})

	now := time.Now()
	preflightMu.Lock()
	for i := 0; i < maxPreflightCacheEntries; i++ {
		preflightCache[fmt.Sprintf("k-%d", i)] = preflightCacheEntry{
			expires: now.Add(time.Duration(i+1) * time.Second),
		}
	}
	preflightMu.Unlock()

	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Access-Control-Max-Age": []string{"3600"}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		}),
	}
	mgr := NewManager()
	defer mgr.CloseIdleConnections()
	target := "https://alkalimakersuite-pa.clients6.google.com/$rpc/google.internal.alkali.applications.makersuite.v1.MakerSuiteService/GenerateContent"
	if err := mgr.preflight(context.Background(), client, target, "", nil); err != nil {
		t.Fatalf("preflight: %v", err)
	}

	preflightMu.Lock()
	defer preflightMu.Unlock()
	if len(preflightCache) > maxPreflightCacheEntries {
		t.Fatalf("preflightCache exceeded cap: len=%d max=%d", len(preflightCache), maxPreflightCacheEntries)
	}
	if _, ok := preflightCache["k-0"]; ok {
		t.Fatalf("expected earliest-expiring entry k-0 to be evicted")
	}
}
